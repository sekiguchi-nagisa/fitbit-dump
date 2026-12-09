package main

import (
	"bufio"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// authEndpoint is the authorization endpoint. It is a variable so that tests
// can point it to a local server.
var authEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"

// authTimeout is how long the auth command waits for the redirect.
const authTimeout = 5 * time.Minute

// callbackPage is shown in the browser after the redirect was received.
const callbackPage = `<!DOCTYPE html>
<html>
<head><meta charset="utf-8"><title>fitbit-dump</title></head>
<body><p>Authorization completed. You can close this tab and go back to the terminal.</p></body>
</html>
`

// authCmd obtains a new access token JSON file with the OAuth 2.0 authorization
// code flow.
type authCmd struct {
	ClientID     string `optional:"" help:"Set OAuth 2.0 client ID (default: client_id in the access token JSON)"`
	ClientSecret string `optional:"" help:"Set OAuth 2.0 client secret (default: client_secret in the access token JSON)"`
	Scope        string `optional:"" help:"Set OAuth 2.0 scopes separated by spaces (default: scope in the access token JSON)"`
	Port         int    `optional:"" default:"0" help:"Set the port of the loopback redirect URI (0 picks a free port)"`
	NoBrowser    bool   `optional:"" default:"false" name:"no-browser" help:"Never open a browser and also accept the redirected URL on stdin"`
}

// authConfigFrom merges the auth command flags with the access token JSON: the
// flags win, and the file supplies the client credentials and the scopes that
// were used previously.
func authConfigFrom(cmd *authCmd, saved *Token) authConfig {
	if saved == nil {
		saved = &Token{}
	}
	cfg := authConfig{
		ClientID:     cmp.Or(cmd.ClientID, saved.ClientID),
		ClientSecret: cmp.Or(cmd.ClientSecret, saved.ClientSecret),
		Scope:        cmp.Or(cmd.Scope, saved.Scope, stepsScope),
		Port:         cmd.Port,
		NoBrowser:    cmd.NoBrowser,
		Timeout:      authTimeout,
	}
	if !cmd.NoBrowser {
		cfg.OpenURL = openBrowser
	}
	return cfg
}

// runAuth replaces the access token JSON file with a newly authorized token.
func runAuth(cmd *authCmd) error {
	// keep a concurrent dump from refreshing the token while it is replaced
	defer lockToken(CLI.Env)()

	// an existing file supplies the client credentials and the scopes
	saved, err := readTokenFile(CLI.Env)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("error LoadToken: %w", err)
	}
	token, err := authorize(authConfigFrom(cmd, saved), os.Stdin, os.Stdout)
	if err != nil {
		return fmt.Errorf("error authorize: %w", err)
	}
	if err = SaveToken(CLI.Env, token); err != nil {
		return fmt.Errorf("error SaveToken: %w", err)
	}
	fmt.Printf("saved the access token to %s\n", CLI.Env)
	return nil
}

// authConfig parameterizes the authorization code flow.
type authConfig struct {
	ClientID     string
	ClientSecret string
	Scope        string
	Port         int
	// NoBrowser disables opening a browser and enables reading the code from in.
	NoBrowser bool
	// Timeout is how long the redirect is awaited.
	Timeout time.Duration
	// OpenURL opens the authorization URL in a browser. It may be nil, in which
	// case the URL is only printed.
	OpenURL func(uri string) error
}

// authorize runs the OAuth 2.0 authorization code flow with PKCE and returns
// the obtained token. The authorization URL is always printed, so that the flow
// can also be completed on a machine that cannot be reached from the browser.
func authorize(cfg authConfig, in io.Reader, out io.Writer) (*Token, error) {
	if cfg.ClientID == "" {
		return nil, errors.New("client_id is required: set client_id in the access token JSON or pass --client-id")
	}
	if cfg.Scope == "" {
		return nil, errors.New("scope is required: set scope in the access token JSON or pass --scope")
	}
	verifier, err := randomToken()
	if err != nil {
		return nil, err
	}
	state, err := randomToken()
	if err != nil {
		return nil, err
	}
	// the listener is bound before the URL is built, because the redirect URI
	// has to name the port that actually listens
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Port))
	if err != nil {
		return nil, fmt.Errorf("error listening on the loopback redirect URI: %w", err)
	}
	defer func() { _ = ln.Close() }()
	redirectURI := "http://" + ln.Addr().String() + "/"

	values := url.Values{}
	values.Set("client_id", cfg.ClientID)
	values.Set("redirect_uri", redirectURI)
	values.Set("response_type", "code")
	values.Set("scope", cfg.Scope)
	values.Set("state", state)
	values.Set("code_challenge", codeChallenge(verifier))
	values.Set("code_challenge_method", "S256")
	// offline and consent are required to obtain a refresh token
	values.Set("access_type", "offline")
	values.Set("prompt", "consent")
	authURL := authEndpoint + "?" + values.Encode()

	fmt.Fprintf(out, "Open this URL in a browser and approve the access:\n\n%s\n\n", authURL)

	callback := newCallbackServer(ln, state)
	defer callback.close()
	var paste io.Reader
	if cfg.NoBrowser {
		paste = in
		fmt.Fprintln(out, "After approving, paste the URL you were redirected to (or the code itself):")
	} else if cfg.OpenURL != nil {
		// a browser may be missing on a headless machine, and the URL is printed anyway
		_ = cfg.OpenURL(authURL)
	}
	fmt.Fprintf(out, "Waiting for the redirect on %s (timeout %s) ...\n", redirectURI, cfg.Timeout)
	code, err := callback.wait(cfg.Timeout, paste)
	if err != nil {
		return nil, err
	}

	values = url.Values{}
	values.Set("grant_type", "authorization_code")
	values.Set("code", code)
	values.Set("redirect_uri", redirectURI)
	values.Set("client_id", cfg.ClientID)
	if cfg.ClientSecret != "" {
		values.Set("client_secret", cfg.ClientSecret)
	}
	values.Set("code_verifier", verifier)
	res, err := tokenRequest(values)
	if err != nil {
		return nil, fmt.Errorf("error exchanging the code: %w", err)
	}
	if res.RefreshToken == "" {
		return nil, errors.New("the token endpoint returned no refresh_token: request offline access on the OAuth consent screen")
	}
	token := &Token{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		AccessToken:  res.AccessToken,
		TokenType:    cmp.Or(res.TokenType, "Bearer"),
		RefreshToken: res.RefreshToken,
		Expiry:       time.Now().Add(time.Duration(res.ExpiresIn) * time.Second),
		Scope:        res.Scope,
	}
	return token, nil
}

// randomToken returns a URL-safe random string used as the PKCE code verifier
// and the OAuth 2.0 state.
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// codeChallenge computes the S256 code challenge of a PKCE code verifier.
func codeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// openBrowser opens uri in the default browser. It is best effort, because a
// headless machine may have no browser and the URL is printed anyway.
func openBrowser(uri string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", uri)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", uri)
	default:
		cmd = exec.Command("xdg-open", uri)
	}
	return cmd.Start()
}

// callbackResult is the authorization code, or the error that replaced it.
type callbackResult struct {
	code string
	err  error
}

// callbackServer receives the redirect of the authorization code flow on the
// loopback listener.
type callbackServer struct {
	state string
	codes chan callbackResult
	srv   *http.Server
}

func newCallbackServer(ln net.Listener, state string) *callbackServer {
	s := &callbackServer{state: state, codes: make(chan callbackResult, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handle)
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return s
}

func (s *callbackServer) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("state") != s.state {
		// a request that does not belong to this flow, such as favicon.ico
		http.Error(w, "unexpected state", http.StatusBadRequest)
		return
	}
	if e := q.Get("error"); e != "" {
		s.send(callbackResult{err: fmt.Errorf("authorization failed: %s: %s", e, strings.TrimSpace(q.Get("error_description")))})
		http.Error(w, "authorization failed: "+e, http.StatusBadRequest)
		return
	}
	code := q.Get("code")
	if code == "" {
		http.Error(w, "no code", http.StatusBadRequest)
		return
	}
	w.Header().Set("content-type", "text/html; charset=utf-8")
	_, _ = fmt.Fprint(w, callbackPage)
	s.send(callbackResult{code: code})
}

// send forwards the first result only, so that a later request cannot block.
func (s *callbackServer) send(res callbackResult) {
	select {
	case s.codes <- res:
	default:
	}
}

// wait returns the authorization code of the redirect. When in is not nil, the
// code is also accepted from in, so that the redirect URL can be pasted on a
// machine that the browser cannot reach.
func (s *callbackServer) wait(timeout time.Duration, in io.Reader) (string, error) {
	if in != nil {
		go func() {
			code, err := readCode(in, s.state)
			if code == "" && err == nil {
				// nothing was pasted, so the redirect is still awaited
				return
			}
			s.send(callbackResult{code: code, err: err})
		}()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-s.codes:
		return res.code, res.err
	case <-timer.C:
		return "", fmt.Errorf("timed out after %s waiting for the redirect", timeout)
	}
}

func (s *callbackServer) close() {
	_ = s.srv.Close()
}

// readCode reads the authorization code from in. A whole redirect URL or a bare
// code is accepted. An empty input returns an empty code, so that the caller can
// keep waiting for the redirect.
func readCode(in io.Reader, state string) (string, error) {
	reader := bufio.NewReader(in)
	for {
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		line = strings.TrimSpace(line)
		if line != "" {
			return parseCode(line, state)
		}
		if errors.Is(err, io.EOF) {
			return "", nil
		}
	}
}

// parseCode extracts the authorization code from a redirect URL or from a bare
// code.
func parseCode(line string, state string) (string, error) {
	u, err := url.Parse(line)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return line, nil
	}
	q := u.Query()
	if e := q.Get("error"); e != "" {
		return "", fmt.Errorf("authorization failed: %s: %s", e, strings.TrimSpace(q.Get("error_description")))
	}
	code := q.Get("code")
	if code == "" {
		return "", fmt.Errorf("the URL contains no code: %s", line)
	}
	if got := q.Get("state"); got != "" && state != "" && got != state {
		return "", errors.New("the URL belongs to a different authorization request: run the command again")
	}
	return code, nil
}
