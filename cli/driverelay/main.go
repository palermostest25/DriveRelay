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
  connect <drive> [-usbip-cmd CMD]   attach a drive as a USB device on this computer; Ctrl-C to disconnect
  create-drive -name N -size-gb G    (admin) create a virtual USB drive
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
		label := fs.String("label", "", "volume label (max 11 chars)")
		profile := fs.String("profile", "dj", "dj or generic")
		fs.Parse(args)
		raw(ctx, c, "POST", "/api/v1/drives", map[string]any{"name": *name, "capacity_bytes": *gb << 30, "label": *label, "profile": *profile})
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
		// Unmodified, signed upstream client (karstx/usbip-macos). Syntax per its README; verify on your Mac.
		return []string{"/Applications/usbip.app/Contents/MacOS/usbip-macos", "-r", "127.0.0.1", "-p", fmt.Sprint(port), "attach", "--busid", busid}
	default:
		return []string{"usbip", "--tcp-port", fmt.Sprint(port), "attach", "-r", "127.0.0.1", "-b", busid}
	}
}

func cmdConnect(ctx context.Context, c *client.Client, cfg *config, args []string) {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	usbipCmd := fs.String("usbip-cmd", "", "override the local USB/IP client command; {port} and {busid} are substituted")
	noAttach := fs.Bool("no-attach", false, "only open the authenticated tunnel; print the port and wait (run your USB/IP client yourself)")
	fs.Parse(reorder(args))
	if fs.NArg() != 1 {
		die("usage: driverelay connect <drive> [-usbip-cmd CMD] [-no-attach]")
	}
	d, err := c.FindDrive(ctx, fs.Arg(0))
	if err != nil {
		die("%v", err)
	}
	att, err := c.Attach(ctx, d.ID, cfg.ClientID)
	if err != nil {
		die("%v", err)
	}
	if att.Session.Resumed {
		fmt.Fprintln(os.Stderr, "warning: this computer still held the lease from an earlier session; the drive is flagged for a check")
	}
	// From here on, always release the lease on exit.
	clean := true
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := c.Release(rctx, att.Session.ID, clean); err != nil {
			fmt.Fprintf(os.Stderr, "release failed: %v\n", err)
			return
		}
		if clean {
			fmt.Println("released; the drive is free and its data is flushed on the server")
		} else {
			fmt.Println("emergency disconnect: drive is fenced; an administrator must Recover and Check it")
		}
	}()

	br, err := client.NewBridge(att)
	if err != nil {
		die("%v", err)
	}
	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go br.Run(bctx, func(err error) { fmt.Fprintf(os.Stderr, "tunnel: %v\n", err) })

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
					fails = 0
				case errors.As(err, &ae) && ae.Status == 409:
					lost <- fmt.Errorf("lease lost: %v", err)
					return
				default:
					if fails++; fails >= 3 {
						fmt.Fprintf(os.Stderr, "warning: server unreachable (%d heartbeats missed): %v\n", fails, err)
					}
				}
			}
		}
	}()

	port := br.Port()
	fmt.Printf("connected to %q (epoch %d); authenticated tunnel on 127.0.0.1:%d\n", d.Name, att.Session.Epoch, port)
	// macOS usbip-macos stays running for the life of the attachment (exit == detached);
	// Linux `usbip attach` exits after handing the connection to the kernel.
	persistentClient := runtime.GOOS == "darwin" || *usbipCmd != ""
	var child *exec.Cmd
	childDone := make(chan error, 1)
	if !*noAttach {
		argv := defaultUSBIPCmd(port, att.Tunnel.BusID)
		if *usbipCmd != "" {
			s := strings.NewReplacer("{port}", fmt.Sprint(port), "{busid}", att.Tunnel.BusID).Replace(*usbipCmd)
			argv = strings.Fields(s)
		}
		child = exec.Command(argv[0], argv[1:]...)
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			clean = true
			die("cannot start USB/IP client %q: %v", argv[0], err)
		}
		go func() { childDone <- child.Wait() }()
		fmt.Println("USB device attached. Eject the volume in Finder/Files first, then press Ctrl-C to disconnect.")
	} else {
		fmt.Printf("run your USB/IP client against 127.0.0.1:%d busid %s; Ctrl-C to disconnect\n", port, att.Tunnel.BusID)
	}

	select {
	case <-ctx.Done():
	case err := <-lost:
		clean = false
		fmt.Fprintln(os.Stderr, "error:", err)
	case err := <-childDone:
		child = nil
		if err != nil || persistentClient {
			fmt.Fprintf(os.Stderr, "USB/IP client exited (%v)\n", err)
		} else {
			// Linux `usbip attach` hands the socket to the kernel (vhci-hcd) and exits successfully.
			// The attachment lives on in the kernel until the bridge connection closes.
			select {
			case <-ctx.Done():
			case err := <-lost:
				clean = false
				fmt.Fprintln(os.Stderr, "error:", err)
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
		}
	}
	cancel() // close the tunnel
	time.Sleep(300 * time.Millisecond)
}

// reorder lets flags appear after the positional drive argument.
func reorder(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flags = append(flags, args[i])
			if !strings.Contains(args[i], "=") && args[i] != "-no-attach" && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, args[i])
		}
	}
	return append(flags, pos...)
}
