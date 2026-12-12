// Command livecheck uploads a generated file to a real Ulnivo server, downloads it back and compares hashes.
//
//	ULNIVO_BASE_URL  server address, for example https://ulnivo.example
//	ULNIVO_TOKEN     API token with the read and upload scopes (never printed)
//	ULNIVO_LIVE_MB   optional size of the test file in MiB, default 1 (use 40 to test several chunks)
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/ulnivo/sdk-go"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("OK: upload, download and hash comparison all passed")
}

func run() error {
	baseURL, token := os.Getenv("ULNIVO_BASE_URL"), os.Getenv("ULNIVO_TOKEN")
	if baseURL == "" || token == "" {
		return fmt.Errorf("set ULNIVO_BASE_URL and ULNIVO_TOKEN first")
	}
	sizeMB := 1
	if v := os.Getenv("ULNIVO_LIVE_MB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("ULNIVO_LIVE_MB must be a whole number")
		}
		sizeMB = n
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	step("opening with the token")
	eng, err := ulnivo.Open(ctx, ulnivo.Config{BaseURL: baseURL, Token: token})
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer eng.Close()

	limits, err := eng.Limits(ctx)
	if err != nil {
		return fmt.Errorf("limits: %w", err)
	}
	fmt.Printf("  api state %q, chunks in flight %d, chunk size %d bytes\n", limits.State, limits.MaxChunksInFlight, limits.ChunkSizeBytes)

	step("listing files")
	files, err := eng.ListFiles(ctx, ulnivo.ListOptions{})
	if err != nil {
		return fmt.Errorf("list: %w", err)
	}
	fmt.Printf("  %d files visible\n", len(files))

	data := make([]byte, sizeMB<<20+17)
	if _, err := rand.Read(data); err != nil {
		return err
	}
	want := sha256.Sum256(data)
	name := fmt.Sprintf("ulnivo-livecheck-%d.bin", time.Now().Unix())

	step(fmt.Sprintf("uploading %s (%d bytes)", name, len(data)))
	start := time.Now()
	uploaded, err := eng.Upload(ctx, bytes.NewReader(data), int64(len(data)), ulnivo.UploadOptions{Name: name})
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	fmt.Printf("  file id %s, %s\n", uploaded.ID, speed(len(data), time.Since(start)))

	dir, err := os.MkdirTemp("", "ulnivo-livecheck-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	step("downloading it back")
	start = time.Now()
	path, _, err := eng.DownloadToFolder(ctx, uploaded.ID, dir, ulnivo.FolderDownloadOptions{})
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	fmt.Printf("  %s\n", speed(len(data), time.Since(start)))

	got, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if sha256.Sum256(got) != want {
		return fmt.Errorf("downloaded bytes differ from what was uploaded")
	}
	fmt.Printf("  the file %s stays on the server; delete it in the web app\n", name)
	return nil
}

func step(text string) { fmt.Println("-", text) }

func speed(n int, d time.Duration) string {
	return fmt.Sprintf("%.1f MiB in %s (%.2f MiB/s)", float64(n)/(1<<20), d.Round(time.Millisecond), float64(n)/(1<<20)/d.Seconds())
}
