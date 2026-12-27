package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestZusbVerbs(t *testing.T) {
	for _, tc := range []struct {
		name, listing, wantStatus string
	}{
		{"missing zpool", "", ""},
		{"failed list", "echo zusb; exit 1", ""},
		{"no pools", "exit 0", "absent"},
		{"other pools", "echo zusb-old; echo zusb >&2", "absent"},
		{"imported", "echo tank; echo zusb; echo zroot", "loaded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			if tc.listing != "" {
				script := "#!/bin/sh\n[ \"$*\" = 'list -H -o name' ] || exit 2\n" + tc.listing + "\n"
				if err := os.WriteFile(filepath.Join(dir, "zpool"), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			original := runCommand
			t.Cleanup(func() { runCommand = original })
			unloads := 0
			unloadErr := errors.New("fake export failed")
			runCommand = func(name string, args ...string) ([]byte, error) {
				if name != "/usr/local/bin/zusb-unload" || len(args) != 0 {
					t.Fatalf("unexpected command %s %v", name, args)
				}
				unloads++
				return nil, unloadErr
			}

			status, statusErr := captureZusbStatus(t)
			if status != tc.wantStatus {
				t.Errorf("status = %q, want %q", status, tc.wantStatus)
			}
			err := runZusbUnload()
			switch tc.wantStatus {
			case "":
				for verb, failure := range map[string]error{"status": statusErr, "unload": err} {
					if failure == nil || !strings.Contains(failure.Error(), "zpool") {
						t.Errorf("%s error = %v, want zpool inspection error", verb, failure)
					}
				}
				if unloads != 0 {
					t.Errorf("export attempted %d times after failed inspection", unloads)
				}
			case "absent":
				if statusErr != nil || err != nil || unloads != 0 {
					t.Errorf("status: %v, unload: %v, calls: %d, want successful no-op", statusErr, err, unloads)
				}
			case "loaded":
				if statusErr != nil || unloads != 1 || !errors.Is(err, unloadErr) {
					t.Errorf("status: %v, unload: %v, calls: %d, want one failed export", statusErr, err, unloads)
				}
			}
		})
	}
}

func captureZusbStatus(t *testing.T) (string, error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "status")
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	os.Stdout = f
	defer func() { os.Stdout = original }()
	statusErr := runZusbStatus()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return trimmed(out), statusErr
}
