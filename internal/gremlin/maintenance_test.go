package gremlin

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeMaintenanceFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestResetBacksUpConfigOnly(t *testing.T) {
	t.Setenv("GREMLIN_HOME", t.TempDir())
	const previous = "malformed TOML ["
	writeMaintenanceFixture(t, configPath(), previous)
	writeMaintenanceFixture(t, taskPath(), "task data")
	for _, args := range [][]string{{"reset"}, {"config", "reset"}} {
		cmd := rootCommand()
		cmd.SetOut(io.Discard)
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(configPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config still exists or could not be checked: %v", err)
	}
	backups, err := filepath.Glob(filepath.Join(configDir(), configBackupPrefix+"*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v, err = %v", backups, err)
	}
	if got, err := os.ReadFile(backups[0]); err != nil || string(got) != previous {
		t.Fatalf("backup = %q, err = %v", got, err)
	}
	if got, err := os.ReadFile(taskPath()); err != nil || string(got) != "task data" {
		t.Fatalf("tasks = %q, err = %v", got, err)
	}
}

func TestPurgeGremlinData(t *testing.T) {
	t.Setenv("GREMLIN_HOME", t.TempDir())
	files := []string{
		configPath(), taskPath(), statePath(), historyPath(),
		filepath.Join(configDir(), configBackupPrefix+"123"),
		filepath.Join(configDir(), "tokens", "google.json"),
		filepath.Join(stateDir(), "runs", "some-run.jsonl"),
		filepath.Join(stateDir(), "tick.log"),
	}
	for _, path := range files {
		writeMaintenanceFixture(t, path, "gremlin data")
	}
	unrelated := filepath.Join(configDir(), "project", "notes.txt")
	writeMaintenanceFixture(t, unrelated, "project data")
	for i := 0; i < 2; i++ {
		if err := purgeGremlinData(); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range files {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists or could not be checked: %v", path, err)
		}
	}
	if got, err := os.ReadFile(unrelated); err != nil || string(got) != "project data" {
		t.Errorf("project notes = %q, err = %v", got, err)
	}
}

func TestUninstallRefusesWhileRunnerIsActive(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GREMLIN_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	t.Setenv("GREMLIN_NPM_PACKAGE", "gremlin-test")
	file, err := lock(runnerLockPath())
	if err != nil || file == nil {
		t.Fatalf("take runner lock: %v", err)
	}
	defer file.Close()
	cmd := rootCommand()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"uninstall", "--purge", "--yes"})
	if err := cmd.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "gremlin is busy") {
		t.Fatalf("uninstall with an active runner: %v", err)
	}
}
