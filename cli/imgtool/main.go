// imgtool: offline helper for drive images (create / inspect).
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: imgtool inspect <image>\n       imgtool create <image> <size-gib> <label>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "inspect":
		r, err := diskimage.Inspect(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(r)
		if !r.OK() {
			os.Exit(3)
		}
	case "create":
		if len(os.Args) != 5 {
			fmt.Fprintln(os.Stderr, "usage: imgtool create <image> <size-gib> <label>")
			os.Exit(2)
		}
		gib, err := strconv.ParseInt(os.Args[3], 10, 64)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bad size:", err)
			os.Exit(2)
		}
		if _, err := os.Stat(os.Args[2]); err == nil {
			fmt.Fprintln(os.Stderr, "refusing to overwrite existing", os.Args[2])
			os.Exit(1)
		}
		if err := diskimage.CreateSparseMBRFAT32(os.Args[2], diskimage.FormatOptions{SizeBytes: gib << 30, Label: os.Args[4]}); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown command", os.Args[1])
		os.Exit(2)
	}
}
