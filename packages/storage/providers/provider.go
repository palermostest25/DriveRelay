// Package providers implements modular storage backends (Local/TrueNAS, S3/MinIO, WebDAV, rclone)
// plus content-addressed chunked incremental image backups and file-level cloud sync.
package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

type ObjectInfo struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
}

type Capabilities struct {
	Kind        string   `json:"kind"`
	Label       string   `json:"label"`
	Available   bool     `json:"available"`
	Note        string   `json:"note,omitempty"`
	SupportsS3  bool     `json:"supports_incremental"`
	AuthMethods []string `json:"auth_methods"`
	Fields      []string `json:"fields"`
}

type Provider interface {
	Kind() string
	Test(ctx context.Context) error
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Exists(ctx context.Context, key string) (bool, error)
	List(ctx context.Context, prefix string) ([]ObjectInfo, error)
	Delete(ctx context.Context, key string) error
}

// Config is the provider-specific JSON configuration (stored encrypted at rest).
type Config struct {
	// Local / TrueNAS / NFS / SMB host mount
	Path string `json:"path,omitempty"`

	// S3 / MinIO / R2 / B2
	Endpoint        string `json:"endpoint,omitempty"`
	Region          string `json:"region,omitempty"`
	Bucket          string `json:"bucket,omitempty"`
	Prefix          string `json:"prefix,omitempty"`
	AccessKeyID     string `json:"access_key_id,omitempty"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
	PathStyle       bool   `json:"path_style,omitempty"`

	// WebDAV
	URL      string `json:"url,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`

	// rclone (Google Drive, OneDrive, Dropbox, SFTP, SMB, etc.)
	RcloneType   string            `json:"rclone_type,omitempty"`   // e.g. "drive", "onedrive", "dropbox", "sftp", "smb"
	RcloneRemote string            `json:"rclone_remote,omitempty"` // optional existing remote name from rclone.conf
	RclonePath   string            `json:"rclone_path,omitempty"`   // folder/path on remote
	RcloneParams map[string]string `json:"rclone_params,omitempty"` // inline rclone backend options (passed via env, never disk)
}

func RedactConfig(c Config) map[string]any {
	out := map[string]any{}
	if c.Path != "" {
		out["path"] = c.Path
	}
	if c.Endpoint != "" {
		out["endpoint"] = c.Endpoint
	}
	if c.Region != "" {
		out["region"] = c.Region
	}
	if c.Bucket != "" {
		out["bucket"] = c.Bucket
	}
	if c.Prefix != "" {
		out["prefix"] = c.Prefix
	}
	if c.AccessKeyID != "" {
		out["access_key_id"] = c.AccessKeyID
	}
	if c.SecretAccessKey != "" {
		out["secret_access_key_set"] = true
	}
	if c.PathStyle {
		out["path_style"] = true
	}
	if c.URL != "" {
		out["url"] = c.URL
	}
	if c.Username != "" {
		out["username"] = c.Username
	}
	if c.Password != "" {
		out["password_set"] = true
	}
	if c.RcloneType != "" {
		out["rclone_type"] = c.RcloneType
	}
	if c.RcloneRemote != "" {
		out["rclone_remote"] = c.RcloneRemote
	}
	if c.RclonePath != "" {
		out["rclone_path"] = c.RclonePath
	}
	if len(c.RcloneParams) > 0 {
		keys := make([]string, 0, len(c.RcloneParams))
		for k := range c.RcloneParams {
			keys = append(keys, k)
		}
		out["rclone_param_keys"] = keys
	}
	return out
}

func Catalog() []Capabilities {
	_, rcloneErr := exec.LookPath("rclone")
	rcloneAvail := rcloneErr == nil
	rcloneNote := "Supports Google Drive, OneDrive, Dropbox, SFTP, SMB, and 40+ remotes via rclone"
	if !rcloneAvail {
		rcloneNote = "rclone binary not found in PATH on this host"
	}
	return []Capabilities{
		{
			Kind: "local", Label: "Local / TrueNAS / NFS / SMB Mount", Available: true, SupportsS3: true,
			Note:        "Atomic synced writes to a local path or mounted TrueNAS/NFS/SMB dataset",
			AuthMethods: []string{"host-mount"}, Fields: []string{"path"},
		},
		{
			Kind: "s3", Label: "S3-Compatible / MinIO / R2 / B2", Available: true, SupportsS3: true,
			Note:        "Native pure-Go AWS SigV4 client; supports custom endpoints and path-style buckets",
			AuthMethods: []string{"access-key"}, Fields: []string{"endpoint", "region", "bucket", "prefix", "access_key_id", "secret_access_key", "path_style"},
		},
		{
			Kind: "webdav", Label: "WebDAV (Nextcloud / TrueNAS / NAS)", Available: true, SupportsS3: true,
			Note:        "Native pure-Go HTTP WebDAV client with automatic parent directory creation",
			AuthMethods: []string{"basic"}, Fields: []string{"url", "username", "password", "prefix"},
		},
		{
			Kind: "rclone", Label: "rclone (Google Drive, OneDrive, Dropbox, SFTP, SMB)", Available: rcloneAvail, SupportsS3: true,
			Note:        rcloneNote,
			AuthMethods: []string{"oauth-token", "credentials", "rclone-config"}, Fields: []string{"rclone_type", "rclone_remote", "rclone_path", "rclone_params"},
		},
	}
}

func Open(kind string, rawJSON []byte) (Provider, error) {
	var cfg Config
	if err := json.Unmarshal(rawJSON, &cfg); err != nil {
		return nil, fmt.Errorf("providers: decode config: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "local":
		return NewLocal(cfg.Path)
	case "s3":
		return NewS3(cfg)
	case "webdav":
		return NewWebDAV(cfg)
	case "rclone":
		return NewRclone(cfg)
	default:
		return nil, fmt.Errorf("providers: unsupported kind %q", kind)
	}
}

func cleanKey(key string) string {
	key = strings.ReplaceAll(key, "\\", "/")
	key = strings.TrimLeft(key, "/")
	parts := strings.Split(key, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, "/")
}
