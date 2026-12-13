package gremlin

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
)

const configBackupPrefix = "config.toml.gremlin-backup-"

func resetCommand() *cobra.Command {
	return noArgs("reset", "Back up the settings and start fresh", func(cmd *cobra.Command) error {
		file, err := lock(configLockPath())
		if err != nil {
			return err
		}
		if file == nil {
			return errors.New("another gremlin command is updating the config")
		}
		defer file.Close()

		view := terminalOutput(cmd.Context())
		view.banner("Reset settings", "")
		info, err := os.Lstat(configPath())
		if errors.Is(err, os.ErrNotExist) {
			view.notice(noteMark, "No settings to reset. Run gremlin init to set up Gremlin.")
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s is not a file", configPath())
		}

		backup, err := os.CreateTemp(configDir(), configBackupPrefix+"*")
		if err != nil {
			return err
		}
		if err := backup.Close(); err != nil {
			return errors.Join(err, os.Remove(backup.Name()))
		}
		if err := os.Rename(configPath(), backup.Name()); err != nil {
			return errors.Join(err, os.Remove(backup.Name()))
		}
		view.notice(successMark, "Settings backed up to %s", backup.Name())
		view.notice(noteMark, "Run gremlin init to set up Gremlin again.")
		return nil
	})
}

func uninstallCommand() *cobra.Command {
	var purge, yes bool
	uninstall := noArgs("uninstall", "Remove Gremlin and its background schedule", func(cmd *cobra.Command) error {
		view := terminalOutput(cmd.Context())
		view.banner("Uninstall Gremlin", "")
		if !yes {
			if !interactiveTerminal() {
				return errors.New("pass --yes to confirm uninstall when running without an interactive terminal")
			}
			question := "Uninstall Gremlin and remove its background schedule? (yes/no)"
			if purge {
				question = "Uninstall Gremlin and permanently delete its local settings, credentials, tasks, and run data? (yes/no)"
			}
			prompt := setupPrompt{reader: bufio.NewReader(cmd.InOrStdin()), view: view}
			answer, err := prompt.ask(question, "no", false, nil)
			if err != nil {
				return err
			}
			if !strings.EqualFold(answer, "yes") && !strings.EqualFold(answer, "y") {
				view.notice(noteMark, "Uninstall canceled.")
				return nil
			}
		}

		executable, err := os.Executable()
		if err != nil {
			return err
		}
		lockPaths := []string{runnerLockPath()}
		if purge {
			lockPaths = append(lockPaths, configLockPath(), taskLockPath())
		}
		for _, path := range lockPaths {
			file, err := lock(path)
			if err != nil {
				return err
			}
			if file == nil {
				return errors.New("gremlin is busy. Let active runs or configuration commands finish, then retry")
			}
			defer file.Close()
		}
		if removed, err := scheduleChange(false, 0); err != nil {
			return fmt.Errorf("could not remove the background schedule: %w", err)
		} else if removed != "" {
			view.notice(successMark, "Removed the background schedule.")
		}
		if purge {
			if err := purgeGremlinData(); err != nil {
				return fmt.Errorf("could not purge local data: %w", err)
			}
			view.notice(successMark, "Purged local Gremlin data.")
		}

		if name := os.Getenv("GREMLIN_NPM_PACKAGE"); name != "" {
			view.notice(noteMark, "To finish, run npm uninstall %s. Add -g for a global install.", name)
			return nil
		}
		if runtime.GOOS == "windows" {
			view.notice(noteMark, "To finish, delete %s after this command exits.", executable)
			return nil
		}
		if err := removeGremlinExecutable(executable); err != nil {
			return err
		}
		view.notice(successMark, "Uninstalled Gremlin.")
		return nil
	})
	uninstall.Long = "Remove Gremlin and its cron or launchd schedule. Use --purge to also delete local settings, credentials, tasks, and run data. For npm and Windows installs, the command prints the final removal step."
	uninstall.Flags().BoolVar(&purge, "purge", false, "Also delete local settings, credentials, tasks, and run data")
	uninstall.Flags().BoolVarP(&yes, "yes", "y", false, "Confirm without prompting")
	return uninstall
}

func purgeGremlinData() error {
	files := []string{configPath(), taskPath(), statePath(), historyPath(), filepath.Join(stateDir(), "tick.log")}
	entries, err := os.ReadDir(configDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), configBackupPrefix) {
			files = append(files, filepath.Join(configDir(), entry.Name()))
		}
	}
	var failed []error
	for _, path := range files {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = append(failed, err)
		}
	}
	for _, dir := range []string{filepath.Join(configDir(), "tokens"), filepath.Join(stateDir(), "runs")} {
		if err := os.RemoveAll(dir); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

func removeGremlinExecutable(path string) error {
	executable, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	alias, _ := exec.LookPath("gremlin")
	link, _ := os.Readlink(alias)
	target, _ := filepath.EvalSymlinks(alias)
	if err := os.Remove(executable); err != nil {
		return err
	}
	if link != "" && target == executable {
		if current, err := os.Readlink(alias); err == nil && current == link {
			return os.Remove(alias)
		}
	}
	return nil
}
