package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	helm3Version = "3.19.0"
	helm3URL     = "https://get.helm.sh/helm-v3.19.0-linux-amd64.tar.gz"
	helm3SHA256  = "a7f81ce08007091b86d8bd696eb4d86b8d0f2e1b9f6c714be62f82f96a594496"

	helm4Version = "4.3.1"
	helm4URL     = "https://get.helm.sh/helm-v4.3.1-linux-amd64.tar.gz"
	helm4SHA256  = "0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b"
)

func cmdInstallHelm(args []string) error {
	fs := flag.NewFlagSet("install-helm", flag.ContinueOnError)
	outputFlag := fs.String("output", "", "output directory (must not exist)")
	majorFlag := fs.String("major", "3", "Helm major version: 3 or 4")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outputFlag == "" {
		return fmt.Errorf("--output is required")
	}
	var wantVer, dlURL, wantSHA string
	switch *majorFlag {
	case "3":
		wantVer, dlURL, wantSHA = helm3Version, helm3URL, helm3SHA256
	case "4":
		wantVer, dlURL, wantSHA = helm4Version, helm4URL, helm4SHA256
	default:
		return fmt.Errorf("unsupported --major %q (expected 3 or 4)", *majorFlag)
	}
	if _, err := os.Lstat(*outputFlag); err == nil {
		return fmt.Errorf("output directory must not already exist: %s", *outputFlag)
	}
	if err := os.MkdirAll(*outputFlag, 0o755); err != nil {
		return err
	}

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get(dlURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed downloading %s: HTTP %d", dlURL, resp.StatusCode)
	}
	const maxArchive = 32 * 1024 * 1024
	archive, err := io.ReadAll(io.LimitReader(resp.Body, maxArchive+1))
	if err != nil {
		return err
	}
	if len(archive) > maxArchive || sha256Hex(archive) != wantSHA {
		return fmt.Errorf("Helm archive size or SHA256 differs from the fixed test tool")
	}

	gr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return err
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	var bin []byte
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Name == "linux-amd64/helm" {
			if hdr.Typeflag != tar.TypeReg || hdr.Size > 100*1024*1024 {
				return fmt.Errorf("expected the regular pinned Helm executable")
			}
			bin, err = io.ReadAll(io.LimitReader(tr, 100*1024*1024+1))
			if err != nil {
				return err
			}
			break
		}
	}
	if len(bin) == 0 {
		return fmt.Errorf("linux-amd64/helm missing from archive")
	}
	execPath, err := filepath.Abs(filepath.Join(*outputFlag, "helm"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(execPath, bin, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(execPath, 0o755); err != nil {
		return err
	}
	out, err := exec.Command(execPath, "version", "--short").Output()
	if err != nil {
		return fmt.Errorf("failed running installed helm: %w", err)
	}
	gotVer := strings.TrimSpace(string(out))
	if !strings.HasPrefix(gotVer, "v"+wantVer+"+") {
		return fmt.Errorf("pinned Helm runtime version differs: got %q want v%s+*", gotVer, wantVer)
	}
	receipt := map[string]any{
		"url":           dlURL,
		"archiveSHA256": wantSHA,
		"binarySHA256":  sha256Hex(bin),
		"version":       gotVer,
	}
	receiptBytes, err := canonicalPrettyJSON(receipt)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(*outputFlag, "receipt.json"), receiptBytes, 0o644)
}
