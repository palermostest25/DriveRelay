// driverelay-server: control plane (REST API + web UI) and the authenticated USB data-plane tunnel.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"
)

var version = "dev"

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	cfg := Config{Version: version}
	flag.StringVar(&cfg.DataDir, "data", envOr("DRIVERELAY_DATA", "/var/lib/driverelay"), "data directory (database, drive images, snapshots)")
	flag.StringVar(&cfg.APIAddr, "api", envOr("DRIVERELAY_API_ADDR", ":8080"), "HTTP listen address for the API and web UI (put behind an HTTPS reverse proxy)")
	flag.StringVar(&cfg.TunnelAddr, "tunnel", envOr("DRIVERELAY_TUNNEL_ADDR", ":3242"), "TLS listen address for the USB data plane")
	flag.StringVar(&cfg.TunnelHost, "tunnel-host", envOr("DRIVERELAY_TUNNEL_HOST", ""), "host name clients should use for the data plane (default: the host they used for the API)")
	tunnelPort, _ := strconv.Atoi(envOr("DRIVERELAY_TUNNEL_PORT", "0"))
	flag.IntVar(&cfg.TunnelPort, "tunnel-port", tunnelPort, "port clients should use for the data plane, if not the listen port (NAT or port mapping)")
	flag.StringVar(&cfg.TLSCert, "tunnel-cert", envOr("DRIVERELAY_TUNNEL_CERT", ""), "optional PEM certificate for the data plane (default: self-signed, pinned by clients)")
	flag.StringVar(&cfg.TLSKey, "tunnel-key", envOr("DRIVERELAY_TUNNEL_KEY", ""), "optional PEM key for the data plane")
	flag.DurationVar(&cfg.LeaseTTL, "lease-ttl", 45*time.Second, "write-lease lifetime without a heartbeat")
	flag.Parse()
	cfg.AdminPass = os.Getenv("DRIVERELAY_ADMIN_PASSWORD")
	cfg.MasterKey = os.Getenv("DRIVERELAY_MASTER_KEY")
	cfg.UpdateURL = os.Getenv("DRIVERELAY_UPDATE_URL")

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(cfg, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(cfg Config, log *slog.Logger) error {
	app, err := NewApp(cfg, log)
	if err != nil {
		return err
	}
	defer app.db.Close()
	if app.tunnel, err = newTunnel(app); err != nil {
		return err
	}
	if err := app.bootstrapAdmin(context.Background()); err != nil {
		return err
	}
	app.recoverAfterRestart(context.Background())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go app.sweeper(ctx)
	go app.syncWorker(ctx)
	errc := make(chan error, 2)
	go func() { errc <- app.tunnel.Serve(ctx, cfg.TunnelAddr) }()
	srv := &http.Server{Addr: cfg.APIAddr, Handler: app.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Info("API and web UI listening", "addr", cfg.APIAddr, "version", cfg.Version, "data", cfg.DataDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case <-ctx.Done():
	case err := <-errc:
		log.Error("component failed", "err", err)
		stop()
	}
	log.Info("shutting down: flushing live drives")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	app.mu.Lock()
	ids := make([]string, 0, len(app.lives))
	for id := range app.lives {
		ids = append(ids, id)
	}
	app.mu.Unlock()
	for _, id := range ids {
		if err := app.closeLive(id); err != nil {
			log.Error("flush failed on shutdown", "drive", id, "err", err)
		}
	}
	return nil
}

// bootstrapAdmin creates the first administrator on an empty database.
func (a *App) bootstrapAdmin(ctx context.Context) error {
	n, err := a.db.CountUsers(ctx)
	if err != nil || n > 0 {
		return err
	}
	pass, generated := a.cfg.AdminPass, false
	if pass == "" {
		b := make([]byte, 12)
		_, _ = rand.Read(b)
		pass, generated = hex.EncodeToString(b), true
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if _, err := a.db.CreateUser(ctx, "admin", string(h), "admin"); err != nil {
		return err
	}
	if generated {
		a.log.Warn("first run: created administrator 'admin' with a generated password; shown once, change it after signing in", "password", pass)
	} else {
		a.log.Info("first run: created administrator 'admin' with the password from DRIVERELAY_ADMIN_PASSWORD")
	}
	return nil
}

// recoverAfterRestart handles sessions that were live when the server stopped. The in-memory
// data plane is gone, so the host's USB session is gone too; the lease is fenced (not freed)
// because the host may have written through a path we did not see complete.
func (a *App) recoverAfterRestart(ctx context.Context) {
	rows, err := a.db.QueryContext(ctx, `SELECT drive_id, epoch FROM leases WHERE state='active'`)
	if err != nil {
		a.log.Error("restart recovery query", "err", err)
		return
	}
	type fe struct {
		id    string
		epoch int64
	}
	var fs []fe
	for rows.Next() {
		var f fe
		rows.Scan(&f.id, &f.epoch)
		fs = append(fs, f)
	}
	rows.Close()
	for _, f := range fs {
		_ = a.leases.Release(ctx, f.id, f.epoch, false)
		_, _ = a.db.ExecContext(ctx, `UPDATE sessions SET closed_at=strftime('%s','now'), close_reason='server restart' WHERE drive_id=? AND closed_at IS NULL`, f.id)
		a.emit("lease.fenced", f.id, "", map[string]any{"epoch": f.epoch, "reason": "server restarted while attached"})
	}
}
