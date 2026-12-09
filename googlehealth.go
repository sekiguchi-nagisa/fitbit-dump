package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// maxRollupDays is the maximum range of a single dailyRollUp request.
	maxRollupDays = 90

	// dailyRollupPageSize is the maximum number of data points of a single dailyRollUp response.
	dailyRollupPageSize = maxRollupDays

	// stepsScope is the OAuth 2.0 scope required to read steps.
	stepsScope = "https://www.googleapis.com/auth/googlehealth.activity_and_fitness.readonly"

	// errHelpAuth is appended to the errors that require re-authentication.
	errHelpAuth = "re-authenticate with \"fitbit-dump auth -e <access token JSON>\""
)

// endpoints are variables so that tests can point them to a local server.
var (
	tokenEndpoint  = "https://oauth2.googleapis.com/token"
	healthEndpoint = "https://health.googleapis.com"
)

var durationPattern = regexp.MustCompile(`^([0-9]+)([dwmy])$`)

// Token is the access token JSON file read by -e.
type Token struct {
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret"`
	AccessToken  string    `json:"access_token"`
	TokenType    string    `json:"token_type"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	Expiry       time.Time `json:"expiry"`
	Scope        string    `json:"scope,omitempty"`
}

// LoadToken reads the access token JSON file.
func LoadToken(path string) (*Token, error) {
	ret, err := readTokenFile(path)
	if err != nil {
		return nil, err
	}
	if ret.AccessToken == "" && ret.RefreshToken == "" {
		return nil, fmt.Errorf("%s: neither access_token nor refresh_token is set", path)
	}
	return ret, nil
}

// readTokenFile reads the access token JSON file without requiring any token to
// be set, so that the auth command can also read a file that only holds the
// client credentials.
func readTokenFile(path string) (*Token, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ret Token
	if err = json.Unmarshal(body, &ret); err != nil {
		return nil, fmt.Errorf("%s: invalid access token JSON: %w", path, err)
	}
	return &ret, nil
}

// SaveToken writes the access token JSON file. The file is replaced atomically,
// so that a concurrent run never reads a partially written token.
func SaveToken(path string, token *Token) error {
	body, err := json.MarshalIndent(token, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		// write through a symlink, so that a token file linked to e.g. a mounted
		// secret keeps pointing at its target
		path = resolved
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		// the directory is not writable although the file may be, so fall back to
		// writing in place rather than failing
		return os.WriteFile(path, body, 0o600)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after a successful rename
	if _, err = tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Refresh obtains a new access token using the refresh token. The access token
// is refreshed on every run, because the expiry recorded in the access token
// JSON does not necessarily match the expiry known to the server. It reports
// whether the token was updated. An expired or revoked refresh token is
// reported as an error that isRefreshTokenExpired recognises.
func (t *Token) Refresh(verbose bool) (bool, error) {
	if t.RefreshToken == "" {
		// without a refresh token the access token has to be used as is
		return false, nil
	}
	if t.ClientID == "" || t.ClientSecret == "" {
		return false, errors.New("cannot refresh the access token: client_id and client_secret are required in the access token JSON")
	}
	values := url.Values{}
	values.Set("grant_type", "refresh_token")
	values.Set("refresh_token", t.RefreshToken)
	values.Set("client_id", t.ClientID)
	values.Set("client_secret", t.ClientSecret)

	if verbose {
		fmt.Println("Update credential ...")
	}
	res, err := tokenRequest(values)
	if err != nil {
		return false, err
	}
	if res.AccessToken == "" {
		return false, errors.New("token endpoint returned no access_token")
	}
	t.AccessToken = res.AccessToken
	if res.RefreshToken != "" {
		t.RefreshToken = res.RefreshToken
	}
	if res.TokenType != "" {
		t.TokenType = res.TokenType
	}
	if res.Scope != "" {
		t.Scope = res.Scope
	}
	t.Expiry = time.Now().Add(time.Duration(res.ExpiresIn) * time.Second)
	if verbose {
		fmt.Println("new access_token: " + t.AccessToken)
		fmt.Println("new expiry: " + t.Expiry.Format(time.RFC3339))
	}
	return true, nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
}

// tokenRequest exchanges values for a token at the token endpoint. An error
// response of the endpoint is returned as a *tokenError, so that the caller can
// tell a rejected grant from a network failure.
func tokenRequest(values url.Values) (*tokenResponse, error) {
	body, err := postForm(tokenEndpoint, values)
	if err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) {
			if tokenErr := parseTokenError(statusErr.Body); tokenErr != nil {
				return nil, tokenErr
			}
		}
		return nil, err
	}
	var res tokenResponse
	if err = json.Unmarshal(body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// tokenError is an error response of the OAuth 2.0 token endpoint, such as
// invalid_grant.
type tokenError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
	URI         string `json:"error_uri"`
}

func parseTokenError(body string) *tokenError {
	var ret tokenError
	if err := json.Unmarshal([]byte(body), &ret); err != nil || ret.Code == "" {
		return nil
	}
	return &ret
}

func (e *tokenError) Error() string {
	msg := fmt.Sprintf("the token endpoint rejected the request (%s", e.Code)
	if e.Description != "" {
		msg += ": " + strings.TrimSpace(e.Description)
	}
	msg += ")"
	switch e.Code {
	case "invalid_grant":
		// the refresh token expired (7 days while the OAuth consent screen is in
		// the "Testing" status) or was revoked
		msg += ": the access token JSON has to be replaced: " + errHelpAuth
	case "invalid_client":
		msg += ": check client_id and client_secret in the access token JSON"
	}
	return msg
}

// isRefreshTokenExpired reports whether err means that the refresh token is no
// longer accepted and has to be replaced by re-authenticating.
func isRefreshTokenExpired(err error) bool {
	var tokenErr *tokenError
	return errors.As(err, &tokenErr) && tokenErr.Code == "invalid_grant"
}

// Steps is a daily step count saved to the SQLite database.
type Steps struct {
	Day   string
	Steps string
}

// GetSteps fetches daily step counts for the past duration (e.g. 1d, 1w, 1m, 1y)
// from the Google Health API.
func GetSteps(token *Token, duration string, verbose bool) ([]Steps, error) {
	start, end, err := durationRange(duration, time.Now())
	if err != nil {
		return nil, err
	}
	var out []Steps
	for from := start; from.Before(end); {
		to := from.AddDate(0, 0, maxRollupDays)
		if to.After(end) {
			to = end
		}
		steps, err := getDailySteps(token, from, to, verbose)
		if err != nil {
			return nil, err
		}
		out = append(out, steps...)
		from = to
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Day < out[j].Day })
	return out, nil
}

// durationRange converts a duration such as "1m" into the civil time range
// [start, end) ending tomorrow, so that today is included.
func durationRange(duration string, now time.Time) (time.Time, time.Time, error) {
	m := durationPattern.FindStringSubmatch(strings.TrimSpace(duration))
	if m == nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid duration %q: use a number followed by d, w, m or y (e.g. 1d, 1w, 1m, 1y)", duration)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid duration %q: must be greater than zero", duration)
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var start time.Time
	switch m[2] {
	case "d":
		start = today.AddDate(0, 0, -n)
	case "w":
		start = today.AddDate(0, 0, -7*n)
	case "m":
		start = today.AddDate(0, -n, 0)
	default: // "y"
		start = today.AddDate(-n, 0, 0)
	}
	return start, today.AddDate(0, 0, 1), nil
}

type civilDate struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
}

func (d civilDate) String() string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, d.Month, d.Day)
}

type civilDateTime struct {
	Date civilDate `json:"date"`
}

func newCivilDateTime(t time.Time) civilDateTime {
	return civilDateTime{Date: civilDate{Year: t.Year(), Month: int(t.Month()), Day: t.Day()}}
}

type civilTimeInterval struct {
	Start civilDateTime `json:"start"`
	End   civilDateTime `json:"end"`
}

type dailyRollUpRequest struct {
	Range          civilTimeInterval `json:"range"`
	WindowSizeDays int               `json:"windowSizeDays"`
	PageSize       int               `json:"pageSize"`
	PageToken      string            `json:"pageToken,omitempty"`
}

type dailyRollUpResponse struct {
	RollupDataPoints []dailyRollUpDataPoint `json:"rollupDataPoints"`
	NextPageToken    string                 `json:"nextPageToken"`
}

type dailyRollUpDataPoint struct {
	CivilStartTime civilDateTime     `json:"civilStartTime"`
	Steps          *stepsRollupValue `json:"steps"`
}

type stepsRollupValue struct {
	CountSum string `json:"countSum"`
}

func getDailySteps(token *Token, from, to time.Time, verbose bool) ([]Steps, error) {
	uri := healthEndpoint + "/v4/users/me/dataTypes/steps/dataPoints:dailyRollUp"
	var out []Steps
	pageToken := ""
	for {
		payload := dailyRollUpRequest{
			Range: civilTimeInterval{
				Start: newCivilDateTime(from),
				End:   newCivilDateTime(to),
			},
			WindowSizeDays: 1,
			PageSize:       dailyRollupPageSize,
			PageToken:      pageToken,
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodPost, uri, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("authorization", "Bearer "+token.AccessToken)
		req.Header.Set("accept", "application/json")
		req.Header.Set("content-type", "application/json")
		if verbose {
			fmt.Printf("%s %s\n%s\n", req.Method, uri, body)
		}
		resBody, err := doRequest(req)
		if err != nil {
			return nil, err
		}
		if verbose {
			fmt.Println(string(resBody))
		}
		var res dailyRollUpResponse
		if err = json.Unmarshal(resBody, &res); err != nil {
			return nil, err
		}
		for _, point := range res.RollupDataPoints {
			if point.Steps == nil {
				// no data was recorded in this window
				continue
			}
			count := point.Steps.CountSum
			if count == "" {
				// the device was worn but recorded no steps
				count = "0"
			}
			out = append(out, Steps{Day: point.CivilStartTime.Date.String(), Steps: count})
		}
		if res.NextPageToken == "" {
			return out, nil
		}
		pageToken = res.NextPageToken
	}
}

func postForm(uri string, values url.Values) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, uri, strings.NewReader(values.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	return doRequest(req)
}

func doRequest(req *http.Request) ([]byte, error) {
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func(Body io.ReadCloser) {
		_ = Body.Close()
	}(res.Body)
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, &httpStatusError{
			Method:     req.Method,
			URL:        req.URL.String(),
			StatusCode: res.StatusCode,
			Status:     res.Status,
			Body:       strings.TrimSpace(string(body)),
		}
	}
	return body, nil
}

// httpStatusError is a non-2xx response from the API.
type httpStatusError struct {
	Method     string
	URL        string
	StatusCode int
	Status     string
	Body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s %s: %s: %s", e.Method, e.URL, e.Status, e.Body)
}

// isUnauthorized reports whether err is a 401 response, which usually means the
// access token has expired.
func isUnauthorized(err error) bool {
	var statusErr *httpStatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized
}
