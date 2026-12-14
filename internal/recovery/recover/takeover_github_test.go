package recover

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

type ghCall struct{ method, path, auth string }

func fakeGitHubAPI(t *testing.T, status int, body string) (*GitHubREST, *[]ghCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []ghCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, ghCall{r.Method, r.URL.Path, r.Header.Get("Authorization")})
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return &GitHubREST{Token: takeoverSecret, BaseURL: srv.URL, Client: srv.Client()}, &calls
}

func TestGitHubRESTRunAttemptStatus(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]awsapi.RunStatus{
		"completed": awsapi.RunCompleted, "in_progress": awsapi.RunInProgress, "queued": awsapi.RunQueued,
		"waiting": awsapi.RunInProgress, "something_new": awsapi.RunInProgress, // never read as ended
	} {
		g, calls := fakeGitHubAPI(t, 200, `{"status":"`+in+`","conclusion":"success"}`)
		got, err := g.RunAttemptStatus(t.Context(), "Drafteame/platform-test", 4821, 2)
		if err != nil || got != want {
			t.Fatalf("%s: got %q, %v want %q", in, got, err, want)
		}
		c := (*calls)[0]
		if c.method != "GET" || c.path != "/repos/Drafteame/platform-test/actions/runs/4821/attempts/2" || c.auth != "Bearer "+takeoverSecret {
			t.Fatalf("call = %+v", c)
		}
	}
}

func TestGitHubRESTErrorsMeanCannotConfirm(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status int
		body   string
		class  string
	}{
		{404, "", telemetry.ClassNotFound}, {500, "", telemetry.ClassServer5xx}, {403, "", telemetry.ClassPermission},
		{200, "not json", telemetry.ClassUnknown}, {200, `{}`, telemetry.ClassUnknown},
	} {
		g, _ := fakeGitHubAPI(t, c.status, c.body)
		st, err := g.RunAttemptStatus(t.Context(), "o/r", 1, 1)
		if err == nil || st != "" {
			t.Fatalf("%d %q: status %q err %v", c.status, c.body, st, err)
		}
		if got := telemetry.ClassifyError(err); got != c.class {
			t.Fatalf("%d %q: class %q, want %q (%v)", c.status, c.body, got, c.class, err)
		}
		var he *HTTPError
		if c.status != 200 && !errors.As(err, &he) {
			t.Fatalf("not an HTTPError: %v", err)
		}
		if strings.Contains(err.Error(), takeoverSecret) {
			t.Fatalf("token in error: %v", err)
		}
	}
}

func TestGitHubRESTUnreachableDoesNotLeakTheToken(t *testing.T) {
	t.Parallel()
	g, _ := fakeGitHubAPI(t, 200, "{}")
	g.BaseURL = "http://127.0.0.1:1" // nothing listens
	_, err := g.RunAttemptStatus(t.Context(), "o/r", 1, 1)
	if err == nil || strings.Contains(err.Error(), takeoverSecret) || strings.Contains(err.Error(), "127.0.0.1:1/repos") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubRESTCancel(t *testing.T) {
	t.Parallel()
	g, calls := fakeGitHubAPI(t, 202, "")
	if err := g.CancelRunAttempt(t.Context(), "o/r", 77, 1); err != nil {
		t.Fatal(err)
	}
	if c := (*calls)[0]; c.method != "POST" || c.path != "/repos/o/r/actions/runs/77/cancel" {
		t.Fatalf("call = %+v", c)
	}
	g2, _ := fakeGitHubAPI(t, 409, "")
	if err := g2.CancelRunAttempt(t.Context(), "o/r", 77, 1); err == nil {
		t.Fatal("409 (cannot cancel) must be an error")
	}
}

func TestGitHubRESTRejectsABadRepoBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	g, calls := fakeGitHubAPI(t, 200, `{"status":"completed"}`)
	for _, repo := range []string{"../../x", "a/b/c", "a/b?x", ""} {
		if _, err := g.RunAttemptStatus(t.Context(), repo, 1, 1); !errors.Is(err, ErrTakeoverInput) {
			t.Fatalf("%q: %v", repo, err)
		}
		if err := g.CancelRunAttempt(t.Context(), repo, 1, 1); !errors.Is(err, ErrTakeoverInput) {
			t.Fatalf("cancel %q: %v", repo, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("%d request(s) sent", len(*calls))
	}
}
