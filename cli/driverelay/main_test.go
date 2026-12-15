package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/palermostest25/DriveRelay/packages/client"
)

func TestBundledMacOSUSBIPCommandPreservesSpaces(t *testing.T) {
	binary := "/Applications/My Apps/DriveRelay.app/Contents/Helpers/usbip.app/Contents/MacOS/usbip-macos"
	t.Setenv("DRIVERELAY_USBIP_BINARY", binary)
	want := []string{binary, "-r", "127.0.0.1", "-p", "12345", "attach", "--busid", "1-1"}
	if got := macOSUSBIPCmd(12345, "1-1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("command = %q, want %q", got, want)
	}
}

type fakeServer struct {
	mu        sync.Mutex
	released  []bool
	heartbeat int // status to return
	srv       *httptest.Server
}

func newFake(t *testing.T, heartbeatStatus int) *fakeServer {
	f := &fakeServer{heartbeat: heartbeatStatus}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/drives", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"id":"d1","name":"Test","capacity_bytes":67108864,"usb_serial":"ABC","access":"write","lease":{"state":"free"}}]`))
	})
	mux.HandleFunc("POST /api/v1/drives/d1/attach", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		w.Write([]byte(`{"session":{"session_id":"s1","drive_id":"d1","epoch":1,"session_token":"drs_x"},"tunnel":{"host":"127.0.0.1","port":1,"busid":"1-1","cert_sha256":"00","heartbeat_seconds":1}}`))
	})
	mux.HandleFunc("POST /api/v1/sessions/s1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(f.heartbeat)
		w.Write([]byte(`{"error":"stale"}`))
	})
	mux.HandleFunc("POST /api/v1/sessions/s1/release", func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Clean bool }
		json.NewDecoder(r.Body).Decode(&b)
		f.mu.Lock()
		f.released = append(f.released, b.Clean)
		f.mu.Unlock()
		io.WriteString(w, `{"released":true}`)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) releases() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.released...)
}

func TestConnectReleasesCleanlyWhenUSBIPClientCannotStart(t *testing.T) {
	f := newFake(t, 200)
	c := client.New(f.srv.URL, "tok")
	code := runConnect(context.Background(), c, &config{ClientID: "me"}, events{json: true}, "Test", "/nonexistent/usbip-binary", false, false)
	if code == 0 {
		t.Fatal("expected failure exit code")
	}
	if r := f.releases(); len(r) != 1 || !r[0] {
		t.Fatalf("lease must be released exactly once and cleanly (device never attached), got %v", r)
	}
}

func TestConnectLeaseLostIsEmergencyRelease(t *testing.T) {
	f := newFake(t, 409)
	c := client.New(f.srv.URL, "tok")
	done := make(chan int, 1)
	go func() {
		done <- runConnect(context.Background(), c, &config{ClientID: "me"}, events{json: true}, "Test", "sleep 60", false, false)
	}()
	select {
	case code := <-done:
		if code == 0 {
			t.Fatal("lost lease must be a failure")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("did not notice the lost lease")
	}
	if r := f.releases(); len(r) != 1 || r[0] {
		t.Fatalf("expected one unclean release, got %v", r)
	}
}

func TestEmergencySignalFencesInsteadOfCleanRelease(t *testing.T) {
	f := newFake(t, 200)
	c := client.New(f.srv.URL, "tok")
	done := make(chan int, 1)
	go func() {
		done <- runConnect(context.Background(), c, &config{ClientID: "me"}, events{json: true}, "Test", "sleep 60", false, false)
	}()
	time.Sleep(1500 * time.Millisecond) // let it attach and start the child
	syscall.Kill(os.Getpid(), syscall.SIGUSR1)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("emergency signal ignored")
	}
	if r := f.releases(); len(r) != 1 || r[0] {
		t.Fatalf("emergency must release unclean, got %v", r)
	}
}
