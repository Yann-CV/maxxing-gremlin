package gremlin

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	googleToken         = "https://oauth2.googleapis.com/token"
	googleAuth          = "https://accounts.google.com/o/oauth2/v2/auth"
	googleScope         = "https://www.googleapis.com/auth/calendar.events.readonly"
	googleWriteScope    = "https://www.googleapis.com/auth/calendar.events"
	microsoftScope      = "offline_access https://graph.microsoft.com/Calendars.Read"
	microsoftWriteScope = "offline_access https://graph.microsoft.com/Calendars.ReadWrite"
)

func calendarScope(c calendarConfig) string {
	if c.Provider == "microsoft" {
		if c.WriteRunLog {
			return microsoftWriteScope
		}
		return microsoftScope
	}
	if c.WriteRunLog {
		return googleWriteScope
	}
	return googleScope
}

func microsoftBase(c calendarConfig) string {
	return "https://login.microsoftonline.com/" + url.PathEscape(fallback(c.Tenant, "common")) + "/oauth2/v2.0"
}
func tokenPath(c calendarConfig) string {
	return filepath.Join(configDir(), "tokens", c.Provider+".json")
}
func basicAuth(username, password string) map[string]string {
	headers := map[string]string{}
	if username != "" {
		headers["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
	}
	return headers
}
func calendarPassword(ctx context.Context, c calendarConfig) (string, error) {
	if c.PasswordEnv != "" {
		value, ok := os.LookupEnv(c.PasswordEnv)
		if !ok {
			return "", fmt.Errorf("the environment variable %s is not set", c.PasswordEnv)
		}
		return value, nil
	}
	if c.PasswordCommand != "" {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", c.PasswordCommand)
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, "cmd", "/C", c.PasswordCommand)
		}
		output, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("calendar.password_command: %w", err)
		}
		return strings.TrimSpace(string(output)), nil
	}
	return c.Password, nil
}
func postForm(ctx context.Context, address string, form url.Values) (object, error) {
	bytes, err := request(ctx, "POST", address, form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json"})
	if err != nil {
		return nil, err
	}
	var response object
	err = json.Unmarshal(bytes, &response)
	return response, err
}
func duration(value any, defaultSeconds float64) time.Duration {
	seconds := number(value)
	if seconds <= 0 {
		seconds = defaultSeconds
	}
	return time.Duration(seconds * float64(time.Second))
}
func tokenSave(c calendarConfig, response, old object) (string, error) {
	access := str(response["access_token"])
	if access == "" {
		return "", errors.New("the calendar service sent no access token")
	}
	response["refresh_token"] = fallback(str(response["refresh_token"]), str(old["refresh_token"]))
	response["expires_at"] = time.Now().Add(duration(response["expires_in"], 3600)).Unix()
	return access, saveJSON(tokenPath(c), response)
}
func accessToken(ctx context.Context, c calendarConfig) (string, error) {
	var token object
	if err := readJSON(tokenPath(c), &token); err != nil {
		return "", fmt.Errorf("read calendar sign-in: %w", err)
	}
	access := str(token["access_token"])
	if access == "" {
		return "", errors.New("not signed in to the calendar: run gremlin login")
	}
	if number(token["expires_at"]) > float64(time.Now().Unix()+60) {
		return access, nil
	}
	refresh := str(token["refresh_token"])
	if refresh == "" {
		return "", errors.New("the calendar sign-in expired: run gremlin login")
	}
	endpoint := googleToken
	form := url.Values{"client_id": {c.ClientID}, "grant_type": {"refresh_token"}, "refresh_token": {refresh}}
	if c.Provider == "microsoft" {
		endpoint = microsoftBase(c) + "/token"
	} else {
		form.Set("client_secret", c.ClientSecret)
	}
	answer, err := postForm(ctx, endpoint, form)
	if err != nil {
		return "", fmt.Errorf("could not refresh calendar sign-in: %w", err)
	}
	return tokenSave(c, answer, token)
}
func randomURL(size int) (string, error) {
	data := make([]byte, size)
	_, err := rand.Read(data)
	return base64.RawURLEncoding.EncodeToString(data), err
}
func googleLogin(ctx context.Context, c calendarConfig, manual bool) error {
	if c.ClientID == "" {
		return errors.New("calendar.client_id is empty")
	}
	verifier, err := randomURL(64)
	if err != nil {
		return err
	}
	state, err := randomURL(16)
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(verifier))
	redirect := "http://127.0.0.1:8085/"
	callback := make(chan url.Values, 1)
	if !manual {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return err
		}
		redirect = "http://" + listener.Addr().String() + "/"
		server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			values := r.URL.Query()
			if r.Method != "GET" || r.URL.Path != "/" || values.Get("state") != state || (values.Get("code") == "" && values.Get("error") == "") {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintln(w, "Sign-in response received. You can close this tab.")
			select {
			case callback <- values:
			default:
			}
		})}
		defer func() {
			shutdown, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = server.Shutdown(shutdown)
			_ = listener.Close()
		}()
		go func() { _ = server.Serve(listener) }()
	}
	params := url.Values{
		"client_id": {c.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"scope": {calendarScope(c)}, "access_type": {"offline"}, "prompt": {"consent"}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}, "code_challenge_method": {"S256"},
	}
	address := googleAuth + "?" + params.Encode()
	view := terminalOutput(ctx)
	if view.interactive() {
		view.section("Google Calendar authorization")
		view.notice(noteMark, "Open this address in your browser.")
		view.print("\n  %s\n\n", address)
	} else {
		view.print("Open this address to authorize gremlin to access Google Calendar:\n\n  %s\n\n", address)
	}
	var query url.Values
	if manual {
		view.prompt("Paste the full address the browser redirects to", "")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return err
		}
		pasted, err := url.Parse(strings.TrimSpace(line))
		if err != nil {
			return errors.New("invalid callback address")
		}
		expected, _ := url.Parse(redirect)
		if pasted.Scheme != expected.Scheme || pasted.Host != expected.Host || pasted.Path != expected.Path {
			return errors.New("unexpected callback address")
		}
		query = pasted.Query()
	} else {
		var opener *exec.Cmd
		switch runtime.GOOS {
		case "darwin":
			opener = exec.Command("open", address)
		case "windows":
			opener = exec.Command("rundll32", "url.dll,FileProtocolHandler", address)
		default:
			opener = exec.Command("xdg-open", address)
		}
		if opener.Start() == nil {
			go func() { _ = opener.Wait() }()
		}
		wait, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		select {
		case query = <-callback:
		case <-wait.Done():
			return fmt.Errorf("waiting for Google sign-in: %w", wait.Err())
		}
	}
	if query.Get("state") != state {
		return errors.New("the sign-in answer did not match this request (state mismatch)")
	}
	if reason := query.Get("error"); reason != "" {
		return fmt.Errorf("Google refused access: %s", reason)
	}
	if query.Get("code") == "" {
		return errors.New("no authorization code came back from Google")
	}
	answer, err := postForm(ctx, googleToken, url.Values{
		"code": {query.Get("code")}, "client_id": {c.ClientID}, "client_secret": {c.ClientSecret}, "redirect_uri": {redirect},
		"grant_type": {"authorization_code"}, "code_verifier": {verifier},
	})
	if err != nil {
		return err
	}
	if str(answer["refresh_token"]) == "" {
		return errors.New("Google sent no refresh token; remove gremlin's access and sign in again")
	}
	_, err = tokenSave(c, answer, nil)
	return err
}
func microsoftLogin(ctx context.Context, c calendarConfig) error {
	if c.ClientID == "" {
		return errors.New("calendar.client_id is empty")
	}
	base := microsoftBase(c)
	flow, err := postForm(ctx, base+"/devicecode", url.Values{"client_id": {c.ClientID}, "scope": {calendarScope(c)}})
	if err != nil {
		return err
	}
	device := str(flow["device_code"])
	if device == "" {
		return errors.New("Microsoft returned no device code")
	}
	view := terminalOutput(ctx)
	if view.interactive() {
		view.section("Microsoft device sign-in")
	}
	view.notice(noteMark, "%s", fallback(str(flow["message"]), fmt.Sprintf("Open %s and enter the code %s", str(flow["verification_uri"]), str(flow["user_code"]))))
	wait, cancel := context.WithTimeout(ctx, duration(flow["expires_in"], 900))
	defer cancel()
	interval := duration(flow["interval"], 5)
	for {
		select {
		case <-wait.Done():
			return fmt.Errorf("waiting for Microsoft sign-in: %w", wait.Err())
		case <-time.After(interval):
		}
		answer, err := postForm(wait, base+"/token", url.Values{
			"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "client_id": {c.ClientID}, "device_code": {device},
		})
		if err == nil {
			_, err = tokenSave(c, answer, nil)
			return err
		}
		var failure *httpFailure
		if errors.As(err, &failure) {
			var data object
			_ = json.Unmarshal(failure.Body, &data)
			switch str(data["error"]) {
			case "authorization_pending":
				continue
			case "slow_down":
				interval += 5 * time.Second
				continue
			}
		}
		return fmt.Errorf("Microsoft sign-in failed: %w", err)
	}
}
