package gremlin

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const cronMarker = "# gremlin-agent"
const launchLabel = "gremlin-agent.tick"

func systemScheduleEnv() map[string]string {
	env := map[string]string{"PATH": fallback(os.Getenv("PATH"), "/usr/local/bin:/usr/bin:/bin")}
	for _, key := range []string{"GREMLIN_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		if value := os.Getenv(key); value != "" {
			env[key] = value
		}
	}
	return env
}
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func cronEntry(executable, log string, interval int) (string, error) {
	if interval > 59 {
		return "", errors.New("cron requires poll_interval_minutes between 1 and 59; use gremlin daemon for a longer interval")
	}
	var env []string
	vars := systemScheduleEnv()
	for _, key := range []string{"PATH", "GREMLIN_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		if value, ok := vars[key]; ok {
			env = append(env, key+"="+shellQuote(value))
		}
	}
	command := fmt.Sprintf("*/%d * * * * %s %s tick >> %s 2>&1", interval, strings.Join(env, " "), shellQuote(executable), shellQuote(log))
	if strings.ContainsAny(command, "\r\n") {
		return "", errors.New("cron paths and environment variables cannot contain newlines")
	}
	return strings.ReplaceAll(command, "%", "\\%") + " " + cronMarker, nil
}
func readCron() ([]string, error) {
	cmd := exec.Command("crontab", "-l")
	body, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && strings.Contains(strings.ToLower(string(exit.Stderr)), "no crontab") {
			return nil, nil
		}
		return nil, fmt.Errorf("could not read crontab: %w", err)
	}
	if len(body) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimRight(string(body), "\n"), "\n"), nil
}
func writeCron(lines []string) error {
	cmd := exec.Command("crontab", "-")
	if len(lines) > 0 {
		cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	} else {
		cmd.Stdin = strings.NewReader("")
	}
	body, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("crontab refused the change: %w %s", err, strings.TrimSpace(string(body)))
	}
	return nil
}
func plistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist")
}
func xmlString(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return "<string>" + b.String() + "</string>"
}
func launchPlist(exe, log string, minutes int) []byte {
	var env strings.Builder
	vars := systemScheduleEnv()
	for _, key := range []string{"PATH", "GREMLIN_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		if value, ok := vars[key]; ok {
			fmt.Fprintf(&env, "<key>%s</key>%s", key, xmlString(value))
		}
	}
	return []byte(fmt.Sprintf("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict><key>Label</key>%s<key>ProgramArguments</key><array>%s<string>tick</string></array><key>StartInterval</key><integer>%d</integer><key>RunAtLoad</key><true/><key>EnvironmentVariables</key><dict>%s</dict><key>StandardOutPath</key>%s<key>StandardErrorPath</key>%s</dict></plist>\n", xmlString(launchLabel), xmlString(exe), minutes*60, env.String(), xmlString(log), xmlString(log)))
}
func scheduleStatus() string {
	switch runtime.GOOS {
	case "windows":
		return ""
	case "darwin":
		if _, err := os.Stat(plistPath()); err == nil {
			return plistPath()
		}
	default:
		lines, _ := readCron()
		for _, line := range lines {
			if strings.HasSuffix(strings.TrimSpace(line), cronMarker) {
				return line
			}
		}
	}
	return ""
}
func scheduleChange(install bool, interval int) (string, error) {
	if runtime.GOOS == "windows" {
		if install {
			return "", errors.New("on Windows, run gremlin daemon from Task Scheduler at log-on")
		}
		return "", nil
	}
	if runtime.GOOS == "darwin" {
		path := plistPath()
		domain := "gui/" + strconv.Itoa(os.Getuid())
		if !install {
			_, err := os.Lstat(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			service := domain + "/" + launchLabel
			if err != nil && exec.Command("launchctl", "print", service).Run() != nil {
				return "", nil
			}
			if body, err := exec.Command("launchctl", "bootout", service).CombinedOutput(); err != nil {
				if errors.Is(err, exec.ErrNotFound) || exec.Command("launchctl", "print", service).Run() == nil {
					return "", fmt.Errorf("launchctl could not unload %s: %w %s", service, err, strings.TrimSpace(string(body)))
				}
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			return path, nil
		}
		executable, log, err := schedulePaths()
		if err != nil {
			return "", err
		}
		old, readErr := os.ReadFile(path)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return "", readErr
		}
		if err := writePrivate(path, launchPlist(executable, log, interval)); err != nil {
			return "", err
		}
		_ = exec.Command("launchctl", "bootout", domain, path).Run()
		if body, err := exec.Command("launchctl", "bootstrap", domain, path).CombinedOutput(); err != nil {
			failure := fmt.Errorf("launchctl could not load %s: %w %s", path, err, strings.TrimSpace(string(body)))
			if readErr == nil {
				if restore := writePrivate(path, old); restore != nil {
					return "", errors.Join(failure, restore)
				}
				return "", errors.Join(failure, exec.Command("launchctl", "bootstrap", domain, path).Run())
			}
			return "", errors.Join(failure, os.Remove(path))
		}
		return "launchd agent " + launchLabel + " (" + path + ")", nil
	}
	lines, err := readCron()
	if err != nil {
		if !install && errors.Is(err, exec.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	var kept []string
	for _, line := range lines {
		if !strings.HasSuffix(strings.TrimSpace(line), cronMarker) {
			kept = append(kept, line)
		}
	}
	if !install {
		if len(lines) == len(kept) {
			return "", nil
		}
		return "crontab entry", writeCron(kept)
	}
	executable, log, err := schedulePaths()
	if err != nil {
		return "", err
	}
	entry, err := cronEntry(executable, log, interval)
	if err != nil {
		return "", err
	}
	return "crontab entry: " + entry, writeCron(append(kept, entry))
}
func schedulePaths() (string, string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	log, err := filepath.Abs(filepath.Join(stateDir(), "tick.log"))
	if err != nil {
		return "", "", err
	}
	return exe, log, os.MkdirAll(filepath.Dir(log), 0700)
}
