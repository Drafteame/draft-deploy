package recover

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// DefaultGitHubAPI is the REST endpoint of github.com.
const DefaultGitHubAPI = "https://api.github.com"

// GitHubREST implements awsapi.GitHub on the GitHub REST API (read run attempt,
// cancel run). The token needs `actions: write` on the repository (cancel) and
// is only ever sent in the Authorization header: it is never in an error text.
type GitHubREST struct {
	Token   string
	BaseURL string       // DefaultGitHubAPI when empty
	Client  *http.Client // a 30 s client when nil
}

// HTTPError is a non-2xx answer of GitHub. HTTPStatusCode lets the telemetry
// classifier map it (403/429 -> permission/throttled, 5xx -> server_5xx).
type HTTPError struct {
	Op     string
	Status int
}

func (e *HTTPError) Error() string { return fmt.Sprintf("github %s: HTTP %d", e.Op, e.Status) }

// HTTPStatusCode implements the interface ClassifyError looks for.
func (e *HTTPError) HTTPStatusCode() int { return e.Status }

var _ awsapi.GitHub = (*GitHubREST)(nil)

func (g *GitHubREST) do(ctx context.Context, method, repo, path, op string) ([]byte, error) {
	if !ValidRepo(repo) {
		return nil, fmt.Errorf("github %s: %w: repository must be owner/name", op, ErrTakeoverInput)
	}
	base := strings.TrimRight(g.BaseURL, "/")
	if base == "" {
		base = DefaultGitHubAPI
	}
	cl := g.Client
	if cl == nil {
		cl = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, nil)
	if err != nil {
		return nil, fmt.Errorf("github %s: %w", op, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github %s: %w", op, redactURL(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("github %s: read body: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &HTTPError{Op: op, Status: resp.StatusCode}
	}
	return body, nil
}

// redactURL drops the *url.Error wrapper (it prints the URL); the cause stays.
func redactURL(err error) error {
	type unwrapper interface{ Unwrap() error }
	if u, ok := err.(unwrapper); ok && u.Unwrap() != nil {
		return u.Unwrap()
	}
	return err
}

// RunAttemptStatus implements awsapi.GitHub. Anything that is not exactly
// "completed" (queued, in_progress, waiting, pending, requested, an unknown
// value) is reported as a run that is not finished: the safe reading.
func (g *GitHubREST) RunAttemptStatus(ctx context.Context, repo string, runID int64, attempt int) (awsapi.RunStatus, error) {
	body, err := g.do(ctx, http.MethodGet, repo, fmt.Sprintf("/repos/%s/actions/runs/%d/attempts/%d", repo, runID, attempt), "run attempt")
	if err != nil {
		return "", err
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Status == "" {
		return "", fmt.Errorf("github run attempt: unreadable answer")
	}
	if out.Status == string(awsapi.RunCompleted) {
		return awsapi.RunCompleted, nil
	}
	if out.Status == string(awsapi.RunQueued) {
		return awsapi.RunQueued, nil
	}
	return awsapi.RunInProgress, nil
}

// CancelRunAttempt implements awsapi.GitHub. GitHub cancels a run, not an
// attempt: the endpoint cancels the latest attempt, and takeover only asks it
// for the attempt that holds the lease, which is the latest one while it runs.
func (g *GitHubREST) CancelRunAttempt(ctx context.Context, repo string, runID int64, _ int) error {
	_, err := g.do(ctx, http.MethodPost, repo, fmt.Sprintf("/repos/%s/actions/runs/%d/cancel", repo, runID), "cancel run")
	return err
}
