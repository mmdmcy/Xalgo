package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const scorerV1 = `// Combines the predicted action probabilities into one score.
pub struct WeightedScorer;

pub const FAVORITE_WEIGHT: f64 = 1.0;
pub const REPLY_WEIGHT: f64 = 13.5;
pub const REPORT_WEIGHT: f64 = -369.0;

impl WeightedScorer {
    /// The weighted sum of each action's predicted probability.
    pub fn combine(&self, predicted: &ActionScores) -> f64 {
        predicted.favorite * FAVORITE_WEIGHT
            + predicted.reply * REPLY_WEIGHT
            + predicted.report * REPORT_WEIGHT
    }
}
`

const visibilityRule = `// Decides how a post is shown to a viewer.
pub enum Action { Allow, Notice, Interstitial, Drop }

/// Sensitive media is shown behind an interstitial unless the viewer
/// opted in to see it.
pub fn sensitive_media_rule(label: &Label, viewer: &Viewer) -> Action {
    if label.sensitive_media && !viewer.show_sensitive_media {
        return Action::Interstitial;
    }
    Action::Allow
}
`

const readmeV1 = `# Feed

## Notable Updates

### March 1st, 2026

- First release.

---

## Overview

Text.
`

const readmeV2 = `# Feed

## Notable Updates

### April 2nd, 2026

- Replies count for more.

### March 1st, 2026

- First release.

---

## Overview

Text.
`

// env gives a test its own HOME, data folder and git settings, and builds
// a small fake x-algorithm repository with one commit.
func env(t *testing.T) (upstream string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	gitcfg := filepath.Join(tmp, "gitconfig")
	os.WriteFile(gitcfg, nil, 0o644)
	for k, v := range map[string]string{
		"HOME": filepath.Join(tmp, "home"), "XALGO_HOME": filepath.Join(tmp, "data"),
		"XDG_DATA_HOME": "", "GIT_CONFIG_GLOBAL": gitcfg, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "test", "GIT_AUTHOR_EMAIL": "test@example.com",
		"GIT_COMMITTER_NAME": "test", "GIT_COMMITTER_EMAIL": "test@example.com",
		"XALGO_PROVIDER": "", "XALGO_MODEL": "", "XALGO_API_KEY": "", "XALGO_BASE_URL": "",
	} {
		t.Setenv(k, v)
	}
	upstream = filepath.Join(tmp, "upstream")
	write(t, upstream, "home-mixer/scorers/weighted_scorer.rs", scorerV1)
	write(t, upstream, "visibility-filtering/rules.rs", visibilityRule)
	write(t, upstream, "README.md", readmeV1)
	write(t, upstream, "vendor/lib/weights.rs", "action weights combined score weighted weights combine\n")
	write(t, upstream, "docs/logo.png", "\x89PNG\x00 action weights score")
	mustGit(t, "", "init", "-q", "-b", "main", upstream)
	mustGit(t, upstream, "add", ".")
	mustGit(t, upstream, "commit", "-q", "-m", "first")
	t.Setenv("XALGO_REPO_URL", upstream)
	return upstream
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// xalgo runs the command line in-process.
func xalgo(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(args, &o, &e)
	return o.String(), e.String(), code
}

// xalgoJSON runs a command with -o json and decodes its output.
func xalgoJSON(t *testing.T, want int, args ...string) map[string]any {
	t.Helper()
	out, errOut, code := xalgo(t, append(args, "-o", "json")...)
	if code != want {
		t.Fatalf("%v: exit %d, want %d\n%s%s", args, code, want, out, errOut)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("%v: not JSON: %v\n%s", args, err, out)
	}
	return m
}

func errCode(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

// secondCommit raises a weight and adds a Notable Update upstream.
func secondCommit(t *testing.T, upstream string) {
	write(t, upstream, "home-mixer/scorers/weighted_scorer.rs", strings.Replace(scorerV1, "13.5", "27.0", 1))
	write(t, upstream, "README.md", readmeV2)
	mustGit(t, upstream, "commit", "-q", "-am", "raise reply weight")
}

// fakeModel serves one canned answer and records the last request.
func fakeModel(t *testing.T, answer string) (*httptest.Server, *http.Request, *[]byte) {
	var last http.Request
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last = *r
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/messages":
			json.NewEncoder(w).Encode(map[string]any{"content": []map[string]string{{"type": "text", "text": answer}}})
		case "/chat/completions":
			json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": answer}}}})
		default:
			http.Error(w, "not found", 404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &last, &body
}

func TestTokens(t *testing.T) {
	cases := map[string][]string{
		"PhoenixScorer":    {"phoenix", "scorer", "phoenixscorer"},
		"FAVORITE_WEIGHT":  {"favorit", "weight", "favoriteweight"},
		"HTTPServer":       {"http", "server", "httpserver"},
		"weights combined": {"weight", "combin"},
		"a b2":             {"b2"},
	}
	for in, want := range cases {
		if got := tokens(in); !reflect.DeepEqual(got, want) {
			t.Errorf("tokens(%q) = %v, want %v", in, got, want)
		}
	}
	if stem("scoring") != stem("scores") || stem("score") != stem("scored") || stem("replies") != stem("reply") {
		t.Error("score forms do not share a stem")
	}
}

func TestParseQueryDropsStopwords(t *testing.T) {
	var got []string
	for _, q := range parseQuery("How are the action weights combined into a score?", 1) {
		got = append(got, q.term)
	}
	want := []string{"action", "weight", "combin", "scor"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSyncPinsAndRecordsPrevious(t *testing.T) {
	up := env(t)
	if m := xalgoJSON(t, 1, "status"); errCode(m) != "not_synced" {
		t.Fatalf("status before sync: %v", m)
	}
	plan := xalgoJSON(t, 0, "sync", "-n")
	if p := plan["plan"].(map[string]any); p["action"] != "clone" {
		t.Fatalf("plan: %v", plan)
	}
	first := mustGit(t, up, "rev-parse", "HEAD")
	if m := xalgoJSON(t, 0, "sync"); m["commit"] != first || m["previous"] != nil {
		t.Fatalf("first sync: %v", m)
	}
	// A sync without upstream changes keeps the pin.
	if m := xalgoJSON(t, 0, "sync"); m["commit"] != first {
		t.Fatalf("second sync: %v", m)
	}
	secondCommit(t, up)
	second := mustGit(t, up, "rev-parse", "HEAD")
	m := xalgoJSON(t, 0, "sync")
	if m["commit"] != second || m["previous"] != first {
		t.Fatalf("sync after upstream change: %v", m)
	}
	st := xalgoJSON(t, 0, "status")
	if st["commit"] != second || st["checked_out"] != true {
		t.Fatalf("status: %v", st)
	}
}

func TestSearch(t *testing.T) {
	env(t)
	xalgoJSON(t, 0, "sync")
	m := xalgoJSON(t, 0, "search", "how are action weights combined into a score", "-text")
	hits := m["results"].([]any)
	if len(hits) == 0 {
		t.Fatal("no results")
	}
	top := hits[0].(map[string]any)
	if top["path"] != "home-mixer/scorers/weighted_scorer.rs" || top["start"] != 1.0 {
		t.Fatalf("top result: %v", top)
	}
	if !strings.Contains(top["text"].(string), "10|     pub fn combine") {
		t.Fatalf("text lacks numbered lines: %q", top["text"])
	}
	for _, h := range hits {
		p := h.(map[string]any)["path"].(string)
		if strings.HasPrefix(p, "vendor/") || strings.HasSuffix(p, ".png") {
			t.Errorf("searched a skipped file: %s", p)
		}
	}
	if m := xalgoJSON(t, 0, "search", "zzzunknownterm"); len(m["results"].([]any)) != 0 {
		t.Errorf("unknown term matched: %v", m)
	}
	if m := xalgoJSON(t, 2, "search"); errCode(m) != "usage" {
		t.Errorf("empty search: %v", m)
	}
}

func TestAskOpenAICompatible(t *testing.T) {
	env(t)
	xalgoJSON(t, 0, "sync")
	srv, req, body := fakeModel(t, "Each predicted probability is multiplied by its weight and summed "+
		"(home-mixer/scorers/weighted_scorer.rs:10-14), e.g. REPLY_WEIGHT is 13.5 (home-mixer/scorers/weighted_scorer.rs:5). "+
		"See also other/file.rs:3.")
	t.Setenv("XALGO_PROVIDER", "openai")
	t.Setenv("XALGO_BASE_URL", srv.URL)
	t.Setenv("XALGO_MODEL", "test-model")
	t.Setenv("XALGO_API_KEY", "test-key-value")

	m := xalgoJSON(t, 0, "ask", "how are action weights combined into a score")
	if got := req.Header.Get("Authorization"); got != "Bearer test-key-value" {
		t.Errorf("authorization header %q", got)
	}
	var sent struct {
		Model    string
		Messages []struct{ Role, Content string }
	}
	json.Unmarshal(*body, &sent)
	if sent.Model != "test-model" || len(sent.Messages) != 2 ||
		!strings.Contains(sent.Messages[1].Content, "=== home-mixer/scorers/weighted_scorer.rs:1-15 ===") ||
		!strings.Contains(sent.Messages[1].Content, "5| pub const REPLY_WEIGHT") {
		t.Fatalf("request lacks the code: %s", *body)
	}
	cites := m["citations"].([]any)
	want := map[string]bool{
		"home-mixer/scorers/weighted_scorer.rs:10-14": true,
		"home-mixer/scorers/weighted_scorer.rs:5":     true,
		"other/file.rs:3": false,
	}
	if len(cites) != len(want) {
		t.Fatalf("citations: %v", cites)
	}
	for _, c := range cites {
		c := c.(map[string]any)
		if want[c["ref"].(string)] != c["verified"] {
			t.Errorf("citation %v", c)
		}
	}
	if strings.Contains(stringify(m), "test-key-value") {
		t.Error("the key is in the output")
	}

	out, _, code := xalgo(t, "ask", "how are action weights combined into a score")
	if code != 0 || !strings.Contains(out, "not in the snippets sent: other/file.rs:3") {
		t.Errorf("text output (exit %d):\n%s", code, out)
	}
}

func TestWhyAnthropic(t *testing.T) {
	env(t)
	xalgoJSON(t, 0, "sync")
	srv, req, body := fakeModel(t, "Sensitive media goes behind an interstitial (visibility-filtering/rules.rs:6-11).")
	t.Setenv("XALGO_PROVIDER", "anthropic")
	t.Setenv("XALGO_BASE_URL", srv.URL)
	t.Setenv("XALGO_MODEL", "test-model")
	t.Setenv("XALGO_API_KEY", "test-key-value")

	m := xalgoJSON(t, 0, "why", "my photo post was hidden behind a sensitive media warning")
	if req.Header.Get("x-api-key") != "test-key-value" || req.Header.Get("anthropic-version") == "" {
		t.Errorf("headers: %v", req.Header)
	}
	var sent struct {
		System   string
		Messages []struct{ Content string }
	}
	json.Unmarshal(*body, &sent)
	if !strings.Contains(sent.System, "what happened to one of their posts") ||
		!strings.Contains(sent.Messages[0].Content, "visibility-filtering/rules.rs") {
		t.Fatalf("request: %s", *body)
	}
	c := m["citations"].([]any)[0].(map[string]any)
	if c["verified"] != true {
		t.Errorf("citation: %v", c)
	}
}

func TestAskRefusals(t *testing.T) {
	env(t)
	if m := xalgoJSON(t, 1, "ask", "-n", "weights"); errCode(m) != "not_synced" {
		t.Errorf("before sync: %v", m)
	}
	xalgoJSON(t, 0, "sync")

	t.Setenv("XALGO_API_KEY", "test-key-value")
	m := xalgoJSON(t, 1, "ask", "how are weights combined")
	if errCode(m) != "no_provider" || !strings.Contains(stringify(m), "XALGO_PROVIDER") ||
		strings.Contains(stringify(m), "test-key-value") {
		t.Errorf("no provider: %v", m)
	}
	t.Setenv("XALGO_PROVIDER", "other")
	if m := xalgoJSON(t, 1, "ask", "weights"); errCode(m) != "bad_provider" {
		t.Errorf("bad provider: %v", m)
	}
	t.Setenv("XALGO_PROVIDER", "openai")
	if m := xalgoJSON(t, 1, "ask", "weights"); errCode(m) != "no_model" {
		t.Errorf("no model: %v", m)
	}

	// Nothing relevant: no model call, an error instead of an answer.
	srv, req, _ := fakeModel(t, "should not be asked")
	t.Setenv("XALGO_BASE_URL", srv.URL)
	t.Setenv("XALGO_MODEL", "test-model")
	if m := xalgoJSON(t, 1, "ask", "what is the capital of France"); errCode(m) != "nothing_found" {
		t.Errorf("unrelated question: %v", m)
	}
	if req.Method != "" {
		t.Error("the model was called for an unrelated question")
	}

	// A provider error is reported, not printed as an answer.
	t.Setenv("XALGO_BASE_URL", srv.URL+"/wrong")
	if m := xalgoJSON(t, 1, "ask", "action weights score"); errCode(m) != "model_error" {
		t.Errorf("provider error: %v", m)
	}
}

func TestAskDryRunNeedsNoProvider(t *testing.T) {
	env(t)
	xalgoJSON(t, 0, "sync")
	out, _, code := xalgo(t, "why", "-n", "my post got fewer replies after people reported it")
	if code != 0 || !strings.Contains(out, "--- system ---") || !strings.Contains(out, "REPORT_WEIGHT") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestChanges(t *testing.T) {
	up := env(t)
	xalgoJSON(t, 0, "sync")
	if m := xalgoJSON(t, 1, "changes", "-n"); errCode(m) != "no_previous_pin" {
		t.Errorf("one pin: %v", m)
	}
	secondCommit(t, up)
	xalgoJSON(t, 0, "sync")

	m := xalgoJSON(t, 0, "changes", "-n")
	if len(m["commits"].([]any)) != 1 || len(m["files"].([]any)) != 2 {
		t.Fatalf("material: %v", m)
	}
	ups := m["notable_updates"].([]any)
	if len(ups) != 1 || ups[0].(map[string]any)["heading"] != "April 2nd, 2026" {
		t.Fatalf("notable updates: %v", ups)
	}
	user := m["prompt"].(map[string]any)["user"].(string)
	if !strings.Contains(user, "+pub const REPLY_WEIGHT: f64 = 27.0;") {
		t.Errorf("patch missing:\n%s", user)
	}

	n := xalgoJSON(t, 0, "changes", "-n", "-notable")
	if strings.Contains(n["prompt"].(map[string]any)["user"].(string), "Patch:") {
		t.Error("-notable sent the patch")
	}

	srv, _, body := fakeModel(t, "Replies now weigh 27.0 (home-mixer/scorers/weighted_scorer.rs:5).")
	t.Setenv("XALGO_PROVIDER", "openai")
	t.Setenv("XALGO_BASE_URL", srv.URL)
	t.Setenv("XALGO_MODEL", "test-model")
	m = xalgoJSON(t, 0, "changes", "HEAD~1", "HEAD")
	if !strings.HasPrefix(m["summary"].(string), "Replies now weigh") || !bytes.Contains(*body, []byte("27.0")) {
		t.Errorf("summary: %v", m)
	}
	if m := xalgoJSON(t, 0, "changes", "HEAD", "HEAD"); len(m["commits"].([]any)) != 0 {
		t.Errorf("same commit: %v", m)
	}
	if m := xalgoJSON(t, 2, "changes", "--upload-pack=x"); errCode(m) != "usage" {
		t.Errorf("option as ref: %v", m)
	}
	if m := xalgoJSON(t, 2, "changes", "-n", "a;b"); errCode(m) != "usage" {
		t.Errorf("bad ref: %v", m)
	}
	if m := xalgoJSON(t, 1, "changes", "-n", "nosuchref"); errCode(m) != "unknown_ref" {
		t.Errorf("unknown ref: %v", m)
	}
}

func TestNotableUpdates(t *testing.T) {
	got := newUpdates(readmeV1, strings.Replace(readmeV2, "First release.", "First public release.", 1))
	if len(got) != 2 || got[0].Heading != "April 2nd, 2026" || got[0].Changed || !got[1].Changed {
		t.Errorf("got %+v", got)
	}
	if len(newUpdates("", "")) != 0 {
		t.Error("updates from nothing")
	}
}

func TestUsageErrorsInJSON(t *testing.T) {
	env(t)
	if m := xalgoJSON(t, 2, "nosuch"); errCode(m) != "usage" {
		t.Errorf("unknown command: %v", m)
	}
	if m := xalgoJSON(t, 2, "search", "-k", "0", "x"); errCode(m) != "usage" {
		t.Errorf("bad -k: %v", m)
	}
	if _, _, code := xalgo(t, "search", "-o", "yaml", "x"); code != 2 {
		t.Errorf("bad -o: exit %d", code)
	}
	if out, _, code := xalgo(t, "help"); code != 0 || !strings.Contains(out, "XALGO_PROVIDER") {
		t.Errorf("help: %d %s", code, out)
	}
}

func stringify(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
