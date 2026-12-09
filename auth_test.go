package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testAuthScope is the OAuth 2.0 scope required to read steps.
const testAuthScope = "https://www.googleapis.com/auth/googlehealth.activity_and_fitness.readonly"

// setTokenEndpoint points the token endpoint to srv for the duration of a test.
func setTokenEndpoint(t *testing.T, srv *httptest.Server) {
	t.Helper()
	old := tokenEndpoint
	tokenEndpoint = srv.URL
	t.Cleanup(func() { tokenEndpoint = old })
}

func TestAuthorizeCompletesWithLoopbackRedirect(t *testing.T) {
	var authQuery url.Values
	var exchanged url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse the form: %s", err)
		}
		exchanged = r.PostForm
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","expires_in":3599,"refresh_token":"new-refresh","token_type":"Bearer","scope":"` + testAuthScope + `"}`))
	}))
	defer srv.Close()
	setTokenEndpoint(t, srv)

	var out strings.Builder
	cfg := authConfig{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		Scope:        testAuthScope,
		Timeout:      10 * time.Second,
		// stand in for the browser: follow the redirect on the loopback URI
		OpenURL: func(uri string) error {
			u, err := url.Parse(uri)
			if err != nil {
				return err
			}
			authQuery = u.Query()
			redirect := authQuery.Get("redirect_uri") + "?" + url.Values{
				"code":  {"auth-code"},
				"state": {authQuery.Get("state")},
			}.Encode()
			res, err := http.Get(redirect)
			if err != nil {
				return err
			}
			defer func() { _ = res.Body.Close() }()
			if res.StatusCode != http.StatusOK {
				t.Errorf("the redirect was answered with %s", res.Status)
			}
			body, err := io.ReadAll(res.Body)
			if err != nil {
				return err
			}
			if !strings.Contains(string(body), "Authorization completed") {
				t.Errorf("unexpected page: %s", body)
			}
			return nil
		},
	}
	token, err := authorize(cfg, nil, &out)
	if err != nil {
		t.Fatalf("authorize returned an error: %s", err)
	}

	if !strings.Contains(out.String(), authEndpoint) {
		t.Errorf("the authorization URL was not printed: %q", out.String())
	}
	if got, want := authQuery.Get("response_type"), "code"; got != want {
		t.Errorf("response_type = %q, want %q", got, want)
	}
	if got, want := authQuery.Get("access_type"), "offline"; got != want {
		t.Errorf("access_type = %q, want %q: a refresh token is required", got, want)
	}
	if got := authQuery.Get("prompt"); !strings.Contains(got, "consent") {
		t.Errorf("prompt = %q, want consent: a refresh token is only returned after consent", got)
	}
	if got, want := authQuery.Get("code_challenge_method"), "S256"; got != want {
		t.Errorf("code_challenge_method = %q, want %q", got, want)
	}
	if !strings.HasPrefix(authQuery.Get("redirect_uri"), "http://127.0.0.1:") {
		t.Errorf("redirect_uri = %q, want a loopback URI", authQuery.Get("redirect_uri"))
	}
	if got, want := authQuery.Get("scope"), testAuthScope; got != want {
		t.Errorf("scope = %q, want %q", got, want)
	}

	if got, want := exchanged.Get("grant_type"), "authorization_code"; got != want {
		t.Errorf("grant_type = %q, want %q", got, want)
	}
	if got, want := exchanged.Get("code"), "auth-code"; got != want {
		t.Errorf("code = %q, want %q", got, want)
	}
	if got, want := exchanged.Get("redirect_uri"), authQuery.Get("redirect_uri"); got != want {
		t.Errorf("redirect_uri = %q, want %q", got, want)
	}
	// the code verifier must match the challenge that was sent to the browser
	if got, want := codeChallenge(exchanged.Get("code_verifier")), authQuery.Get("code_challenge"); got != want {
		t.Errorf("code_challenge of the verifier = %q, want %q", got, want)
	}

	for name, pair := range map[string][2]string{
		"access_token":  {token.AccessToken, "new-access"},
		"refresh_token": {token.RefreshToken, "new-refresh"},
		"client_id":     {token.ClientID, "client-id"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", name, pair[0], pair[1])
		}
	}
	if token.ClientSecret != "client-secret" {
		t.Errorf("client_secret was not kept: %q", token.ClientSecret)
	}
	if token.Scope != testAuthScope {
		t.Errorf("scope = %q, want %q", token.Scope, testAuthScope)
	}
	if !token.Expiry.After(time.Now()) {
		t.Errorf("expiry = %s, want a future time", token.Expiry)
	}
}

func TestAuthorizeAcceptsPastedCode(t *testing.T) {
	var exchanged url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse the form: %s", err)
		}
		exchanged = r.PostForm
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","expires_in":3599,"refresh_token":"new-refresh","token_type":"Bearer"}`))
	}))
	defer srv.Close()
	setTokenEndpoint(t, srv)

	// the browser redirected to a machine that cannot be reached, so the code is
	// pasted on the terminal
	cfg := authConfig{
		ClientID:  "client-id",
		Scope:     testAuthScope,
		NoBrowser: true,
		Timeout:   10 * time.Second,
		OpenURL: func(uri string) error {
			t.Error("a browser was opened although --no-browser was given")
			return nil
		},
	}
	var out strings.Builder
	token, err := authorize(cfg, strings.NewReader("pasted-code\n"), &out)
	if err != nil {
		t.Fatalf("authorize returned an error: %s", err)
	}
	if !strings.Contains(out.String(), "paste the URL") {
		t.Errorf("the prompt was not printed: %q", out.String())
	}
	if got, want := exchanged.Get("code"), "pasted-code"; got != want {
		t.Errorf("code = %q, want %q", got, want)
	}
	if token.RefreshToken != "new-refresh" {
		t.Errorf("refresh_token = %q, want %q", token.RefreshToken, "new-refresh")
	}
}

func TestAuthorizeRequiresClientID(t *testing.T) {
	cfg := authConfig{Scope: testAuthScope, Timeout: time.Second}
	_, err := authorize(cfg, nil, io.Discard)
	if err == nil {
		t.Fatal("authorize did not return an error without a client ID")
	}
	if !strings.Contains(err.Error(), "client_id") {
		t.Errorf("error = %q, want it to mention client_id", err)
	}
}

func TestAuthorizeRequiresRefreshToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// no refresh_token: offline access was not granted
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","expires_in":3599,"token_type":"Bearer"}`))
	}))
	defer srv.Close()
	setTokenEndpoint(t, srv)

	cfg := authConfig{
		ClientID:  "client-id",
		Scope:     testAuthScope,
		NoBrowser: true,
		Timeout:   10 * time.Second,
	}
	_, err := authorize(cfg, strings.NewReader("pasted-code\n"), io.Discard)
	if err == nil {
		t.Fatal("authorize did not return an error without a refresh token")
	}
	if !strings.Contains(err.Error(), "refresh_token") {
		t.Errorf("error = %q, want it to mention refresh_token", err)
	}
}

func TestAuthorizeReportsRedirectError(t *testing.T) {
	cfg := authConfig{
		ClientID:  "client-id",
		Scope:     testAuthScope,
		NoBrowser: true,
		Timeout:   10 * time.Second,
	}
	// the user denied the access
	line := "http://127.0.0.1:8080/?error=access_denied&error_description=denied"
	_, err := authorize(cfg, strings.NewReader(line+"\n"), io.Discard)
	if err == nil {
		t.Fatal("authorize did not return an error for a denied access")
	}
	if !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("error = %q, want it to mention access_denied", err)
	}
}

func TestAuthorizeTimesOut(t *testing.T) {
	cfg := authConfig{
		ClientID: "client-id",
		Scope:    testAuthScope,
		Timeout:  50 * time.Millisecond,
	}
	_, err := authorize(cfg, nil, io.Discard)
	if err == nil {
		t.Fatal("authorize did not return an error on timeout")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %q, want it to mention the timeout", err)
	}
}

func TestParseCode(t *testing.T) {
	for _, tt := range []struct {
		line string
		code string
		want string
	}{
		{line: "4/0AeanS0", want: "4/0AeanS0"},
		{line: "http://127.0.0.1:8080/?state=st&code=abc", code: "st", want: "abc"},
		{line: "  http://127.0.0.1:8080/?code=abc&state=st  ", code: "st", want: "abc"},
	} {
		got, err := parseCode(strings.TrimSpace(tt.line), tt.code)
		if err != nil {
			t.Fatalf("parseCode(%q) returned an error: %s", tt.line, err)
		}
		if got != tt.want {
			t.Errorf("parseCode(%q) = %q, want %q", tt.line, got, tt.want)
		}
	}
}

func TestParseCodeRejectsAnotherRequest(t *testing.T) {
	// a URL of another authorization request must not be accepted, because its
	// code belongs to a different code verifier
	_, err := parseCode("http://127.0.0.1:8080/?state=other&code=abc", "expected")
	if err == nil {
		t.Fatal("parseCode accepted a URL of another authorization request")
	}
	if !strings.Contains(err.Error(), "different authorization request") {
		t.Errorf("error = %q, want it to mention the request", err)
	}
}

func TestAuthConfigFallsBackToTokenFile(t *testing.T) {
	saved := &Token{ClientID: "file-id", ClientSecret: "file-secret", Scope: testAuthScope}

	// the flags win over the token file
	cfg := authConfigFrom(&authCmd{ClientID: "flag-id", ClientSecret: "flag-secret", Port: 8123}, saved)
	if cfg.ClientID != "flag-id" || cfg.ClientSecret != "flag-secret" {
		t.Errorf("cfg = %+v, want the flag values", cfg)
	}
	if cfg.Scope != testAuthScope {
		t.Errorf("scope = %q, want %q from the token file", cfg.Scope, testAuthScope)
	}
	if cfg.Port != 8123 {
		t.Errorf("port = %d, want 8123", cfg.Port)
	}
	if cfg.OpenURL == nil {
		t.Error("a browser is opened unless --no-browser is given")
	}

	// without any stored scope, the scope required to read steps is used
	cfg = authConfigFrom(&authCmd{NoBrowser: true}, &Token{ClientID: "file-id"})
	if cfg.ClientID != "file-id" {
		t.Errorf("client_id = %q, want %q from the token file", cfg.ClientID, "file-id")
	}
	if cfg.Scope != stepsScope {
		t.Errorf("scope = %q, want %q", cfg.Scope, stepsScope)
	}
	if cfg.OpenURL != nil {
		t.Error("--no-browser must not open a browser")
	}

	// --no-browser enables the prompt, so a scope is never missing
	if cfg := authConfigFrom(&authCmd{}, nil); cfg.Scope == "" {
		t.Error("scope is empty without a token file")
	}
}

func TestSaveTokenIsAtomicAndPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")
	if err := SaveToken(path, &Token{AccessToken: "access"}); err != nil {
		t.Fatalf("SaveToken returned an error: %s", err)
	}
	if err := SaveToken(path, &Token{AccessToken: "replaced"}); err != nil {
		t.Fatalf("the second SaveToken returned an error: %s", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("failed to stat the token file: %s", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode = %o, want 600", perm)
	}
	// no temporary file may be left behind
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("failed to read the directory: %s", err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("the directory holds %v, want only the token file", names)
	}
	token, err := LoadToken(path)
	if err != nil {
		t.Fatalf("LoadToken returned an error: %s", err)
	}
	if token.AccessToken != "replaced" {
		t.Errorf("access_token = %q, want %q", token.AccessToken, "replaced")
	}
}

func TestSaveTokenWritesThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "secret.json")
	if err := SaveToken(target, &Token{AccessToken: "access"}); err != nil {
		t.Fatalf("SaveToken returned an error: %s", err)
	}
	link := filepath.Join(dir, "token.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("failed to create a symlink: %s", err)
	}
	if err := SaveToken(link, &Token{AccessToken: "replaced"}); err != nil {
		t.Fatalf("SaveToken returned an error: %s", err)
	}
	// the symlink must survive, so that a mounted secret keeps working
	if fi, err := os.Lstat(link); err != nil {
		t.Fatalf("failed to lstat the symlink: %s", err)
	} else if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the token file was replaced by a regular file")
	}
	token, err := LoadToken(target)
	if err != nil {
		t.Fatalf("LoadToken returned an error: %s", err)
	}
	if token.AccessToken != "replaced" {
		t.Errorf("access_token = %q, want %q", token.AccessToken, "replaced")
	}
}

func TestRefreshTokenExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
	}))
	defer srv.Close()
	setTokenEndpoint(t, srv)

	token := &Token{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		AccessToken:  "access",
		RefreshToken: "refresh",
	}
	_, err := token.Refresh(false)
	if err == nil {
		t.Fatal("Refresh did not return an error for an expired refresh token")
	}
	if !isRefreshTokenExpired(err) {
		t.Errorf("isRefreshTokenExpired(%v) = false, want true", err)
	}
	if !strings.Contains(err.Error(), "fitbit-dump auth") {
		t.Errorf("error = %q, want it to suggest re-authentication", err)
	}
	if !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("error = %q, want it to mention invalid_grant", err)
	}
}

func TestRefreshOtherTokenErrorIsNotExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"Unauthorized"}`))
	}))
	defer srv.Close()
	setTokenEndpoint(t, srv)

	token := &Token{
		ClientID:     "client-id",
		ClientSecret: "bad-secret",
		AccessToken:  "access",
		RefreshToken: "refresh",
	}
	_, err := token.Refresh(false)
	if err == nil {
		t.Fatal("Refresh did not return an error")
	}
	// a wrong client secret must not be reported as an expired refresh token,
	// otherwise the user would re-authenticate for nothing
	if isRefreshTokenExpired(err) {
		t.Errorf("isRefreshTokenExpired(%v) = true, want false", err)
	}
	if !strings.Contains(err.Error(), "client_id") {
		t.Errorf("error = %q, want it to mention the client credentials", err)
	}
}

func TestRunReportsExpiredRefreshToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer srv.Close()
	setTokenEndpoint(t, srv)

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token.json")
	if err := SaveToken(tokenPath, &Token{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		AccessToken:  "access",
		RefreshToken: "refresh",
	}); err != nil {
		t.Fatalf("SaveToken returned an error: %s", err)
	}

	setCLI(t, tokenPath, filepath.Join(dir, "out.sqlite3"), "1d")
	err := run(&CLI.Dump)
	if err == nil {
		t.Fatal("run did not return an error for an expired refresh token")
	}
	// the wrapped error must stay recognisable, so that main can exit with
	// exitAuthRequired and a cron job can notify someone
	if !isRefreshTokenExpired(err) {
		t.Errorf("isRefreshTokenExpired(%v) = false, want true through the wrapping", err)
	}
}

func TestSaveTokenFallsBackWhenTheDirectoryIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")
	if err := SaveToken(path, &Token{AccessToken: "access"}); err != nil {
		t.Fatalf("SaveToken returned an error: %s", err)
	}
	// a root-owned 755 directory is common for /etc, so the file must be written
	// in place instead of failing on the temporary file
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Skipf("failed to make the directory read-only: %s", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := SaveToken(path, &Token{AccessToken: "replaced"}); err != nil {
		t.Fatalf("SaveToken returned an error in a read-only directory: %s", err)
	}
	token, err := LoadToken(path)
	if err != nil {
		t.Fatalf("LoadToken returned an error: %s", err)
	}
	if token.AccessToken != "replaced" {
		t.Errorf("access_token = %q, want %q", token.AccessToken, "replaced")
	}
}

func TestLockTokenIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.json")
	unlock := lockToken(path)
	// the lock file must live next to the token file, so that a second run of the
	// command finds the same lock
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Errorf("the lock file was not created: %s", err)
	}
	unlock()
}

func TestExitCode(t *testing.T) {
	if got := exitCode(nil); got != 0 {
		t.Errorf("exitCode(nil) = %d, want 0", got)
	}
	if got := exitCode(errors.New("boom")); got != exitFailure {
		t.Errorf("exitCode(boom) = %d, want %d", got, exitFailure)
	}
	// an expired refresh token has to be distinguishable by the exit status, so
	// that a cron job can notify someone
	expired := fmt.Errorf("error Refresh: %w", &tokenError{Code: "invalid_grant"})
	if got := exitCode(expired); got != exitAuthRequired {
		t.Errorf("exitCode(invalid_grant) = %d, want %d", got, exitAuthRequired)
	}
	if got := exitCode(fmt.Errorf("error Refresh: %w", &tokenError{Code: "invalid_client"})); got == exitAuthRequired {
		t.Errorf("exitCode(invalid_client) = %d, want not %d", got, exitAuthRequired)
	}
}
