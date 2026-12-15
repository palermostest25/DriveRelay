// driverelay: administration and connection CLI.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/palermostest25/DriveRelay/packages/client"
)

type config struct {
	Server   string `json:"server"`
	Token    string `json:"token"`
	ClientID string `json:"client_id"`
}

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.Getenv("HOME")
	}
	return filepath.Join(dir, "driverelay", "config.json")
}

func loadConfig() (*config, error) {
	// Environment takes precedence (used by the macOS app, which keeps the token in the Keychain).
	if srv, tok := os.Getenv("DRIVERELAY_SERVER"), os.Getenv("DRIVERELAY_TOKEN"); srv != "" && tok != "" {
		id := os.Getenv("DRIVERELAY_CLIENT_ID")
		if id == "" {
			host, _ := os.Hostname()
			id = host
		}
		return &config{Server: strings.TrimRight(srv, "/"), Token: tok, ClientID: id}, nil
	}
	b, err := os.ReadFile(configPath())
	if err != nil {
		return nil, errors.New("not signed in: run `driverelay login`")
	}
	c := &config{}
	return c, json.Unmarshal(b, c)
}

func saveConfig(c *config) error {
	p := configPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(p, b, 0o600)
}

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", a...)
	os.Exit(1)
}

const usage = `usage: driverelay <command>

  login -server URL -user NAME       sign in (password from $DRIVERELAY_PASSWORD or prompt)
  drives                             list drives you can access
  connect <drive> [-readonly] [-usbip-cmd CMD]  attach a drive as a USB device; Ctrl-C to disconnect
  create-drive -name N -size-gb G [-fs fat32|exfat|raw] [-scheme mbr|gpt|none]  (admin) create a virtual USB drive
  snapshot <drive>                   (admin) take a consistent snapshot
  check <drive>                      (admin) structural filesystem check
  recover <drive>                    (admin) clear a fenced lease after an interrupted session
  api METHOD PATH [JSON]             raw API call (scripting)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "login" {
		cmdLogin(ctx, args)
		return
	}
	cfg, err := loadConfig()
	if err != nil {
		die("%v", err)
	}
	c := client.New(cfg.Server, cfg.Token)
	switch cmd {
	case "drives":
		ds, err := c.Drives(ctx)
		if err != nil {
			die("%v", err)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tCAPACITY\tUSED\tACCESS\tLEASE\tHOLDER")
		for _, d := range ds {
			used := "-"
			if d.UsedBytes != nil {
				used = human(*d.UsedBytes)
			}
			state := d.Lease.State
			if d.NeedsCheck {
				state += " (needs check)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", d.Name, human(d.CapacityBytes), used, d.Access, state, d.Lease.Client)
		}
		tw.Flush()
	case "connect":
		cmdConnect(ctx, c, cfg, args)
	case "create-drive":
		fs := flag.NewFlagSet("create-drive", flag.ExitOnError)
		name := fs.String("name", "", "drive name")
		gb := fs.Int64("size-gb", 8, "capacity in GiB")
		fsType := fs.String("fs", "fat32", "filesystem: fat32, exfat, or raw")
		scheme := fs.String("scheme", "", "partition scheme: mbr, gpt, or none (default auto)")
		label := fs.String("label", "", "volume label (max 11 chars)")
		profile := fs.String("profile", "dj", "dj or generic")
		wt := fs.Bool("write-through", false, "sync every SCSI write durably (WCE=0)")
		fs.Parse(args)
		raw(ctx, c, "POST", "/api/v1/drives", map[string]any{
			"name": *name, "capacity_bytes": *gb << 30, "filesystem": *fsType,
			"partition_scheme": *scheme, "label": *label, "profile": *profile, "write_through": *wt,
		})
	case "snapshot", "check", "recover":
		if len(args) != 1 {
			die("usage: driverelay %s <drive>", cmd)
		}
		d, err := c.FindDrive(ctx, args[0])
		if err != nil {
			die("%v", err)
		}
		path := "/api/v1/drives/" + d.ID + "/" + cmd
		if cmd == "snapshot" {
			path += "s"
		}
		raw(ctx, c, "POST", path, nil)
	case "api":
		if len(args) < 2 {
			die("usage: driverelay api METHOD PATH [JSON]")
		}
		var body any
		if len(args) > 2 {
			if err := json.Unmarshal([]byte(args[2]), &body); err != nil {
				die("bad JSON: %v", err)
			}
		}
		raw(ctx, c, strings.ToUpper(args[0]), args[1], body)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func raw(ctx context.Context, c *client.Client, method, path string, body any) {
	var out json.RawMessage
	if err := c.Do(ctx, method, path, body, &out); err != nil {
		die("%v", err)
	}
	if len(out) > 0 {
		var buf any
		json.Unmarshal(out, &buf)
		b, _ := json.MarshalIndent(buf, "", "  ")
		fmt.Println(string(b))
	}
}

func human(n int64) string {
	const u = 1024
	if n < u {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(u), 0
	for m := n / u; m >= u; m /= u {
		div *= u
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func cmdLogin(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	server := fs.String("server", "", "server base URL, e.g. https://relay.example.com")
	user := fs.String("user", "", "username")
	fs.Parse(args)
	if *server == "" || *user == "" {
		die("usage: driverelay login -server URL -user NAME")
	}
	pass := os.Getenv("DRIVERELAY_PASSWORD")
	if pass == "" {
		fmt.Fprint(os.Stderr, "Password: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		pass = strings.TrimRight(line, "\r\n")
	}
	tok, err := client.New(*server, "").Login(ctx, *user, pass)
	if err != nil {
		die("%v", err)
	}
	cfg := &config{Server: strings.TrimRight(*server, "/"), Token: tok}
	if old, err := loadConfig(); err == nil {
		cfg.ClientID = old.ClientID
	}
	if cfg.ClientID == "" {
		b := make([]byte, 8)
		rand.Read(b)
		host, _ := os.Hostname()
		cfg.ClientID = host + "-" + hex.EncodeToString(b)
	}
	if err := saveConfig(cfg); err != nil {
		die("%v", err)
	}
	fmt.Println("signed in; credentials saved to", configPath())
}

// defaultUSBIPCmd returns the local USB/IP client invocation for this platform.
func defaultUSBIPCmd(port int, busid string) []string {
	switch runtime.GOOS {
	case "darwin":
		return macOSUSBIPCmd(port, busid)
	default:
		return []string{"usbip", "--tcp-port", fmt.Sprint(port), "attach", "-r", "127.0.0.1", "-b", busid}
	}
}

func macOSUSBIPCmd(port int, busid string) []string {
	// The native app supplies its verified, bundled executable. Keep the standalone CLI default.
	binary := os.Getenv("DRIVERELAY_USBIP_BINARY")
	if binary == "" {
		binary = "/Applications/usbip.app/Contents/MacOS/usbip-macos"
	}
	return []string{binary, "-r", "127.0.0.1", "-p", fmt.Sprint(port), "attach", "--busid", busid}
}

// events writes human-readable lines, or one JSON object per line with -json (used by the macOS app).
type events struct{ json bool }

func (e events) emit(name, human string, kv map[string]any) {
	if e.json {
		m := map[string]any{"event": name, "ts": time.Now().Unix()}
		for k, v := range kv {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		fmt.Println(string(b))
		return
	}
	if human != "" {
		if name == "error" || name == "warning" {
			fmt.Fprintln(os.Stderr, human)
		} else {
			fmt.Println(human)
		}
	}
}

func cmdConnect(ctx context.Context, c *client.Client, cfg *config, args []string) {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	usbipCmd := fs.String("usbip-cmd", "", "override the local USB/IP client command; {port} and {busid} are substituted")
	noAttach := fs.Bool("no-attach", false, "only open the authenticated tunnel; print the port and wait (run your USB/IP client yourself)")
	readOnly := fs.Bool("readonly", false, "attach as a hardware write-protected USB drive (SCSI WP=1)")
	jsonOut := fs.Bool("json", false, "emit one JSON event per line (for GUI front-ends)")
	fs.Parse(reorder(args))
	ev := events{json: *jsonOut}
	if fs.NArg() != 1 {
		die("usage: driverelay connect <drive> [-readonly] [-usbip-cmd CMD] [-no-attach] [-json]")
	}
	if code := runConnect(ctx, c, cfg, ev, fs.Arg(0), *usbipCmd, *noAttach, *readOnly); code != 0 {
		os.Exit(code)
	}
}

// runConnect returns a process exit code. It never calls os.Exit itself, so the deferred lease
// release always runs once the lease has been taken.
func runConnect(ctx context.Context, c *client.Client, cfg *config, ev events, driveRef, usbipCmd string, noAttach, readOnly bool) int {
	d, err := c.FindDrive(ctx, driveRef)
	if err != nil {
		ev.emit("error", "error: "+err.Error(), map[string]any{"error": err.Error(), "stage": "find"})
		return 1
	}
	mode := "write"
	if readOnly {
		mode = "read"
	}
	att, err := c.AttachAs(ctx, d.ID, cfg.ClientID, mode, clientName())
	if err != nil {
		ev.emit("error", "error: "+err.Error(), map[string]any{"error": err.Error(), "stage": "attach"})
		return 1
	}
	if att.Session.Resumed {
		ev.emit("warning", "warning: this computer still held the lease from an earlier session; the drive is flagged for a check", map[string]any{"resumed": true})
	}
	// From here on, always release the lease on exit. clean=false only when the USB side may
	// not have detached properly or the lease was lost.
	clean := true
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := c.Release(rctx, att.Session.ID, clean); err != nil {
			ev.emit("error", "release failed: "+err.Error(), map[string]any{"error": err.Error(), "stage": "release"})
			return
		}
		if clean {
			ev.emit("released", "released; the drive is free and its data is flushed on the server", map[string]any{"clean": true})
		} else {
			ev.emit("released", "disconnected without a clean eject: the drive will be checked and repaired the next time it is connected", map[string]any{"clean": false})
		}
	}()

	br, err := client.NewBridge(att)
	if err != nil {
		ev.emit("error", "error: "+err.Error(), map[string]any{"error": err.Error(), "stage": "bridge"})
		return 1
	}
	var dataPlaneLost atomic.Value // error that made the bridge give up, if any
	br.OnEvent = func(kind string, err error) {
		switch kind {
		case "reconnecting":
			ev.emit("reconnecting", fmt.Sprintf("network dropped (%v); reconnecting, the drive stays mounted…", err), map[string]any{"error": fmt.Sprint(err)})
		case "reconnected":
			ev.emit("reconnected", "reconnected; nothing was lost", nil)
		case "lost":
			dataPlaneLost.Store(err)
			ev.emit("data_plane_lost", fmt.Sprintf("could not reconnect: %v", err), map[string]any{"error": fmt.Sprint(err)})
		}
	}
	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go br.Run(bctx, func(err error) {
		ev.emit("tunnel_error", "tunnel: "+err.Error(), map[string]any{"error": err.Error()})
	})

	// Lease heartbeat. If the lease is lost the session is dead and must not look healthy.
	lost := make(chan error, 1)
	go func() {
		iv := time.Duration(att.Tunnel.HeartbeatSeconds) * time.Second
		if iv <= 0 {
			iv = 10 * time.Second
		}
		t := time.NewTicker(iv)
		defer t.Stop()
		fails := 0
		for {
			select {
			case <-bctx.Done():
				return
			case <-t.C:
				hctx, hc := context.WithTimeout(bctx, 10*time.Second)
				err := c.Heartbeat(hctx, att.Session.ID)
				hc()
				var ae *client.APIError
				switch {
				case err == nil:
					if fails > 0 {
						ev.emit("heartbeat_recovered", "server reachable again", nil)
					}
					fails = 0
				case errors.As(err, &ae) && ae.Status == 409:
					lost <- whyLost(bctx, c, att.Session.ID, err)
					return
				default:
					fails++
					ev.emit("heartbeat_failed", fmt.Sprintf("warning: server unreachable (%d heartbeats missed): %v", fails, err),
						map[string]any{"count": fails, "error": err.Error()})
				}
			}
		}
	}()

	// Takeover requests from other computers. The GUI decides what to do (eject and hand
	// over, or ask the person); the terminal client just warns.
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		shown := ""
		for {
			select {
			case <-bctx.Done():
				return
			case <-t.C:
			}
			sctx, sc := context.WithTimeout(bctx, 5*time.Second)
			st, err := c.SessionStatus(sctx, att.Session.ID)
			sc()
			if err != nil {
				continue
			}
			switch {
			case st.Takeover != nil && st.Takeover.ID+fmt.Sprint(st.Takeover.Force) != shown:
				shown = st.Takeover.ID + fmt.Sprint(st.Takeover.Force)
				who := st.Takeover.ByUser
				if st.Takeover.ByClientName != "" {
					who += " (" + st.Takeover.ByClientName + ")"
				}
				secs := st.Takeover.RemainingMs / 1000
				ev.emit("takeover_requested", fmt.Sprintf("%s wants this drive; eject it within %ds or it will be handed over", who, max(secs, 0)),
					map[string]any{"id": st.Takeover.ID, "by_user": st.Takeover.ByUser, "by_client_name": st.Takeover.ByClientName,
						"force": st.Takeover.Force, "remaining_ms": st.Takeover.RemainingMs})
			case st.Takeover == nil && shown != "":
				shown = ""
				ev.emit("takeover_cleared", "", nil)
			}
		}
	}()

	port := br.Port()
	ev.emit("attached", fmt.Sprintf("connected to %q (epoch %d, %s); authenticated tunnel on 127.0.0.1:%d", d.Name, att.Session.Epoch, mode, port),
		map[string]any{"drive": d.Name, "drive_id": d.ID, "serial": d.USBSerial, "epoch": att.Session.Epoch, "mode": mode, "port": port,
			"resumed": att.Session.Resumed, "needs_check": att.Session.NeedsCheck, "recovered": att.Session.Recovered, "session_id": att.Session.ID})
	if att.Session.NeedsCheck {
		ev.emit("needs_check", "the drive was not ejected cleanly last time; check it (macOS: diskutil repairVolume) before relying on it", nil)
	}

	// macOS usbip-macos stays running for the life of the attachment (exit == detached);
	// Linux `usbip attach` exits after handing the connection to the kernel.
	persistentClient := runtime.GOOS == "darwin" || usbipCmd != ""
	var child *exec.Cmd
	childDone := make(chan error, 1)
	if !noAttach {
		argv := defaultUSBIPCmd(port, att.Tunnel.BusID)
		if usbipCmd != "" {
			s := strings.NewReplacer("{port}", fmt.Sprint(port), "{busid}", att.Tunnel.BusID).Replace(usbipCmd)
			argv = strings.Fields(s)
		}
		child = exec.Command(argv[0], argv[1:]...)
		if ev.json {
			child.Stdout, child.Stderr = os.Stderr, os.Stderr // keep stdout a clean event stream
		} else {
			child.Stdout, child.Stderr = os.Stdout, os.Stderr
		}
		if err := child.Start(); err != nil {
			// The USB side never started, so nothing can have been written: release cleanly.
			ev.emit("error", fmt.Sprintf("error: cannot start USB/IP client %q: %v", argv[0], err),
				map[string]any{"error": err.Error(), "stage": "usbip_start", "command": argv[0]})
			return 1
		}
		go func() { childDone <- child.Wait() }()
		ev.emit("device_started", "USB device attached. Eject the volume in Finder/Files first, then press Ctrl-C to disconnect.", nil)
	} else {
		ev.emit("tunnel_ready", fmt.Sprintf("run your USB/IP client against 127.0.0.1:%d busid %s; Ctrl-C to disconnect", port, att.Tunnel.BusID),
			map[string]any{"port": port, "busid": att.Tunnel.BusID})
	}

	// SIGUSR1 = emergency disconnect requested by the GUI: skip the graceful path and fence the drive.
	emergency := make(chan os.Signal, 1)
	signal.Notify(emergency, syscall.SIGUSR1)
	defer signal.Stop(emergency)

	exit := 0
	select {
	case <-ctx.Done():
	case <-emergency:
		clean = false
		exit = 1
		ev.emit("emergency", "emergency disconnect requested: the drive will be checked and repaired the next time it is connected", nil)
	case err := <-lost:
		clean = false
		exit = 1
		emitLost(ev, err)
	case err := <-childDone:
		child = nil
		if err != nil || persistentClient {
			// The device went away underneath us (server dropped the connection, or the client crashed).
			clean = false
			exit = 1
			reason := "usbip"
			if dp, _ := dataPlaneLost.Load().(error); dp != nil {
				reason = "network"
			}
			ev.emit("usbip_exited", fmt.Sprintf("USB/IP client exited (%v)", err), map[string]any{"error": fmt.Sprint(err), "reason": reason})
		} else {
			// Linux `usbip attach` hands the socket to the kernel (vhci-hcd) and exits successfully.
			// The attachment lives on in the kernel until the bridge connection closes.
			select {
			case <-ctx.Done():
			case err := <-lost:
				clean = false
				exit = 1
				emitLost(ev, err)
			}
		}
	}
	if child != nil && child.Process != nil {
		_ = child.Process.Signal(syscall.SIGTERM)
		select {
		case <-childDone:
		case <-time.After(10 * time.Second):
			_ = child.Process.Kill()
			clean = false // could not detach cleanly
			exit = 1
		}
	}
	cancel() // close the tunnel
	time.Sleep(300 * time.Millisecond)
	return exit
}

// reorder lets flags appear after the positional drive argument.
func reorder(args []string) []string {
	boolFlags := map[string]bool{
		"-no-attach": true, "--no-attach": true,
		"-json": true, "--json": true,
		"-readonly": true, "--readonly": true,
	}
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flags = append(flags, args[i])
			if !strings.Contains(args[i], "=") && !boolFlags[args[i]] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, args[i])
		}
	}
	return append(flags, pos...)
}

// clientName is how this computer is shown to others ("in use by alice on Studio Mac").
func clientName() string {
	if n := strings.TrimSpace(os.Getenv("DRIVERELAY_CLIENT_NAME")); n != "" {
		return n
	}
	h, _ := os.Hostname()
	return strings.TrimSuffix(h, ".local")
}

// leaseLostError says why the server ended this session.
type leaseLostError struct {
	reason, by string
	err        error
}

func (e *leaseLostError) Error() string {
	if e.reason == "taken_over" {
		return fmt.Sprintf("%s took over this drive", e.by)
	}
	return fmt.Sprintf("lease lost: %v", e.err)
}

func whyLost(ctx context.Context, c *client.Client, sessionID string, err error) error {
	le := &leaseLostError{err: err}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if st, serr := c.SessionStatus(sctx, sessionID); serr == nil {
		le.reason = st.ClosedReason
		if st.TakenOver != nil {
			le.by = fmt.Sprint(st.TakenOver["by"])
			if n, _ := st.TakenOver["by_client"].(string); n != "" {
				le.by += " (" + n + ")"
			}
		}
	}
	return le
}

func emitLost(ev events, err error) {
	kv := map[string]any{"error": err.Error()}
	var le *leaseLostError
	if errors.As(err, &le) {
		kv["reason"], kv["by"] = le.reason, le.by
	}
	ev.emit("lease_lost", "error: "+err.Error(), kv)
}
