package providers

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
)

// TestProviderConformance runs the same object-store contract and an incremental
// image backup/restore round trip against every backend that is reachable here.
//
//	local   always
//	rclone  when the rclone binary is on PATH (uses rclone's "local" backend)
//	s3      when DRIVERELAY_TEST_S3 holds a provider config JSON (e.g. MinIO)
//	webdav  when DRIVERELAY_TEST_WEBDAV holds a provider config JSON
//
// CI starts MinIO and an rclone WebDAV server so all four run there.
func TestProviderConformance(t *testing.T) {
	type backend struct{ kind, cfg string }
	backends := []backend{{"local", `{"path":` + quote(t.TempDir()) + `}`}}
	if _, err := exec.LookPath("rclone"); err == nil {
		backends = append(backends, backend{"rclone", `{"rclone_type":"local","rclone_path":` + quote(t.TempDir()) + `}`})
	} else {
		t.Log("rclone not on PATH: skipping rclone backend")
	}
	for _, env := range []struct{ kind, name string }{{"s3", "DRIVERELAY_TEST_S3"}, {"webdav", "DRIVERELAY_TEST_WEBDAV"}} {
		if v := os.Getenv(env.name); v != "" {
			backends = append(backends, backend{env.kind, v})
		} else {
			t.Logf("%s unset: skipping %s backend", env.name, env.kind)
		}
	}

	for _, b := range backends {
		t.Run(b.kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			p, err := Open(b.kind, []byte(b.cfg))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if err := p.Test(ctx); err != nil {
				t.Fatalf("Test: %v", err)
			}
			// Unique run prefix so shared buckets/servers never see stale keys.
			run := "conf-" + time.Now().Format("150405.000000")

			// Missing keys.
			if ok, err := p.Exists(ctx, run+"/missing"); err != nil || ok {
				t.Fatalf("Exists(missing) = %v, %v; want false, nil", ok, err)
			}

			// Put/Get/Exists with nested keys and a binary payload.
			payload := bytes.Repeat([]byte{0, 1, 2, 0xff, 'x'}, 40_000)
			keys := []string{run + "/a/one.bin", run + "/a/sp ace+plus=eq@at/two.bin", run + "/three.bin"}
			for _, k := range keys {
				if err := p.Put(ctx, k, bytes.NewReader(payload), int64(len(payload))); err != nil {
					t.Fatalf("Put(%s): %v", k, err)
				}
			}
			for _, k := range keys {
				ok, err := p.Exists(ctx, k)
				if err != nil || !ok {
					t.Fatalf("Exists(%s) = %v, %v; want true", k, ok, err)
				}
				rc, err := p.Get(ctx, k)
				if err != nil {
					t.Fatalf("Get(%s): %v", k, err)
				}
				got, err := io.ReadAll(rc)
				rc.Close()
				if err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("Get(%s) returned %d bytes (err %v), want identical %d bytes", k, len(got), err, len(payload))
				}
			}

			// Overwrite replaces content.
			if err := p.Put(ctx, keys[2], strings.NewReader("short"), 5); err != nil {
				t.Fatalf("overwrite: %v", err)
			}
			rc, err := p.Get(ctx, keys[2])
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(rc)
			rc.Close()
			if string(got) != "short" {
				t.Fatalf("after overwrite got %q", got)
			}

			// List is recursive under a prefix and reports sizes.
			objs, err := p.List(ctx, run+"/a")
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			var listed []string
			for _, o := range objs {
				listed = append(listed, o.Key)
				if o.Size != int64(len(payload)) {
					t.Errorf("List size for %s = %d, want %d", o.Key, o.Size, len(payload))
				}
			}
			sort.Strings(listed)
			want := []string{run + "/a/sp ace+plus=eq@at/two.bin", run + "/a/one.bin"}
			sort.Strings(want)
			if strings.Join(listed, ",") != strings.Join(want, ",") {
				t.Fatalf("List(%s/a) = %v, want %v", run, listed, want)
			}

			// Delete removes; deleting again is not an error.
			if err := p.Delete(ctx, keys[0]); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if ok, _ := p.Exists(ctx, keys[0]); ok {
				t.Fatalf("key still exists after Delete")
			}
			if err := p.Delete(ctx, keys[0]); err != nil {
				t.Fatalf("second Delete should be a no-op, got %v", err)
			}

			// Incremental image backup + restore through this backend.
			dir := t.TempDir()
			img := filepath.Join(dir, "drive.img")
			if err := diskimage.Create(img, diskimage.CreateOptions{
				SizeBytes: 64 << 20, PartitionScheme: diskimage.SchemeGPT, Filesystem: diskimage.FSExFAT, Label: "CONF",
			}); err != nil {
				t.Fatal(err)
			}
			_, mk, err := BackupImageIncremental(ctx, p, run+"/backups", "drv", "snap1", img, nil)
			if err != nil {
				t.Fatalf("backup: %v", err)
			}
			m2, _, err := BackupImageIncremental(ctx, p, run+"/backups", "drv", "snap2", img, nil)
			if err != nil {
				t.Fatalf("second backup: %v", err)
			}
			if m2.UploadedChunks != 0 {
				t.Fatalf("unchanged image re-uploaded %d chunks", m2.UploadedChunks)
			}
			restored := filepath.Join(dir, "restored.img")
			if _, err := RestoreImageIncremental(ctx, p, run+"/backups", mk, restored); err != nil {
				t.Fatalf("restore: %v", err)
			}
			a, _ := os.ReadFile(img)
			r, _ := os.ReadFile(restored)
			if !bytes.Equal(a, r) {
				t.Fatalf("restored image differs from original")
			}

			// Leave shared stores clean.
			left, _ := p.List(ctx, run)
			for _, o := range left {
				_ = p.Delete(ctx, o.Key)
			}
		})
	}
}

func quote(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}
