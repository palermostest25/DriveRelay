package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/palermostest25/DriveRelay/packages/protocol/usbip"
	"github.com/palermostest25/DriveRelay/packages/storage/blockfile"
	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
)

func main() {
	var (
		listenAddr   = flag.String("listen", "0.0.0.0:3241", "TCP listen address for USB/IP server")
		imagePath    = flag.String("image", "/var/lib/vusb-poc/userspace-8g.img", "Path to persistent backing disk image")
		sizeGB       = flag.Int64("size-gb", 8, "Disk image capacity in GiB if creating a new image")
		label        = flag.String("label", "VUSB_USER", "FAT32 volume label (max 11 chars)")
		busID        = flag.String("busid", "1-1", "Exported USB/IP bus ID")
		serial       = flag.String("serial", "D417E00000000002", "Persistent USB serial number (>= 12 hex chars)")
		manufacturer = flag.String("manufacturer", "VirtualUSB", "USB manufacturer string")
		product      = flag.String("product", "Virtual Flash Drive", "USB product string")
		vidHex       = flag.String("vid", "1209", "USB Vendor ID (hex)")
		pidHex       = flag.String("pid", "735c", "USB Product ID (hex)")
		speedName    = flag.String("speed", "high", "USB speed: high (USB 2.0 480Mbps) or super (USB 3.x 5Gbps)")
		readOnly     = flag.Bool("readonly", false, "Expose device as write-protected")
		removable    = flag.Bool("removable", true, "Set SCSI RMB=1 removable media flag")
	)
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if err := ensureImage(*imagePath, *sizeGB*1024*1024*1024, *label, logger); err != nil {
		logger.Error("failed to prepare backing image", "err", err)
		os.Exit(1)
	}

	blk, err := blockfile.Open(*imagePath, *readOnly)
	if err != nil {
		logger.Error("failed to open backing image", "err", err)
		os.Exit(1)
	}
	defer blk.Close()

	vid, err := parseHex16(*vidHex)
	if err != nil {
		logger.Error("invalid --vid", "err", err)
		os.Exit(1)
	}
	pid, err := parseHex16(*pidHex)
	if err != nil {
		logger.Error("invalid --pid", "err", err)
		os.Exit(1)
	}

	speed := usbip.SpeedHigh
	if strings.EqualFold(*speedName, "super") {
		speed = usbip.SpeedSuper
	}

	id := usbip.DefaultIdentity(*busID, *serial)
	id.VendorID = vid
	id.ProductID = pid
	id.Manufacturer = *manufacturer
	id.Product = *product
	id.Speed = speed
	id.Removable = *removable

	dev := usbip.NewMassStorageDevice(id, blk, usbip.DeviceCallbacks{
		OnEject: func() {
			logger.Info("host requested SCSI START STOP UNIT safe eject", "busid", *busID, "serial", *serial)
		},
		OnSync: func() {
			logger.Debug("durable fdatasync completed", "busid", *busID)
		},
	})

	reg := usbip.NewStaticRegistry(dev)
	srv := usbip.NewServer(reg, logger)

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		logger.Error("failed to listen", "addr", *listenAddr, "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Info("userspace USB/IP mass-storage worker listening",
		"addr", ln.Addr().String(),
		"busid", id.BusID,
		"vid_pid", fmt.Sprintf("%04x:%04x", id.VendorID, id.ProductID),
		"serial", id.SerialNumber,
		"speed", *speedName,
		"size_gib", *sizeGB,
		"removable", id.Removable,
		"image", *imagePath,
	)

	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if dev.Stats.SCSICommands.Load() > 0 {
					logger.Info("worker stats",
						"scsi_cmds", dev.Stats.SCSICommands.Load(),
						"scsi_errs", dev.Stats.SCSIErrors.Load(),
						"read_ops", dev.Stats.ReadOps.Load(),
						"write_ops", dev.Stats.WriteOps.Load(),
						"read_mb", dev.Stats.ReadBytes.Load()/(1024*1024),
						"write_mb", dev.Stats.WriteBytes.Load()/(1024*1024),
						"sync_ops", dev.Stats.SyncOps.Load(),
						"dirty_chunks", len(blk.DirtyChunks()),
					)
				}
			}
		}
	}()

	if err := srv.Serve(ctx, ln); err != nil {
		logger.Error("server exited with error", "err", err)
		os.Exit(1)
	}
	logger.Info("worker shut down cleanly")
}

func ensureImage(path string, sizeBytes int64, label string, logger *slog.Logger) error {
	if _, err := os.Stat(path); err == nil {
		logger.Info("using existing backing disk image", "path", path)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	logger.Info("creating sparse MBR+FAT32 disk image", "path", path, "size_bytes", sizeBytes, "label", label)
	return diskimage.CreateSparseMBRFAT32(path, diskimage.FormatOptions{
		SizeBytes:    sizeBytes,
		Label:        label,
		VolumeSerial: 0xD417E002,
	})
}

func parseHex16(s string) (uint16, error) {
	s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "0x")
	v, err := strconv.ParseUint(s, 16, 16)
	return uint16(v), err
}
