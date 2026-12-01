package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const defaultRepoURL = "https://github.com/xai-org/x-algorithm.git"

// state is what sync records in the data folder.
type state struct {
	RepoURL  string `json:"repo_url"`
	Commit   string `json:"commit"`
	Previous string `json:"previous,omitempty"`
	SyncedAt string `json:"synced_at"`
}

// dataDir returns the tool's data folder.
func dataDir() (string, error) {
	if d := os.Getenv("XALGO_HOME"); d != "" {
		return d, nil
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "xalgo"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errorf("no_home", "set XALGO_HOME", "cannot find the home folder: %v", err)
	}
	return filepath.Join(home, ".local", "share", "xalgo"), nil
}

func repoURL() string {
	if u := os.Getenv("XALGO_REPO_URL"); u != "" {
		return u
	}
	return defaultRepoURL
}

// paths returns the clone folder and the state file.
func paths() (clone, stateFile string, err error) {
	d, err := dataDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(d, "x-algorithm"), filepath.Join(d, "state.json"), nil
}

func loadState() (*state, string, error) {
	clone, sf, err := paths()
	if err != nil {
		return nil, "", err
	}
	b, err := os.ReadFile(sf)
	if os.IsNotExist(err) {
		return nil, clone, errorf("not_synced", "xalgo sync", "no pinned clone of x-algorithm yet")
	}
	if err != nil {
		return nil, clone, err
	}
	var st state
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, clone, errorf("bad_state", "xalgo sync", "cannot read %s: %v", sf, err)
	}
	return &st, clone, nil
}

func saveState(sf string, st *state) error {
	b, _ := json.MarshalIndent(st, "", "  ")
	tmp := sf + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, sf)
}

// git runs git with args in dir and returns its standard output.
func git(dir string, args ...string) (string, error) {
	sub := args[0]
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errorf("git", "", "git %s: %s", sub, msg)
	}
	return stdout.String(), nil
}

var refPattern = regexp.MustCompile(`^[A-Za-z0-9._/~^@{}-]+$`)

// resolve turns a ref given by the user into a full commit id.
func resolve(clone, ref string) (string, error) {
	if !refPattern.MatchString(ref) || strings.HasPrefix(ref, "-") {
		return "", usageErr("not a valid commit or ref: %q", ref)
	}
	out, err := git(clone, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", errorf("unknown_ref", "xalgo sync, or pick a commit from: git -C "+clone+" log --oneline",
			"no commit %q in the clone", ref)
	}
	return strings.TrimSpace(out), nil
}

func cmdSync(args []string, out *output) error {
	fs, format := newFlags("sync")
	dry := fs.Bool("n", false, "show the plan, change nothing")
	pos, err := parse(fs, format, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("sync takes no arguments")
	}
	clone, sf, err := paths()
	if err != nil {
		return err
	}
	url := repoURL()
	_, statErr := os.Stat(filepath.Join(clone, ".git"))
	exists := statErr == nil
	plan := map[string]any{"repo_url": url, "clone": clone}
	if exists {
		plan["action"] = "fetch"
	} else {
		plan["action"] = "clone"
	}
	if *dry {
		out.emit(map[string]any{"plan": plan}, func(w io.Writer) {
			fmt.Fprintf(w, "would %s %s into %s and pin its newest commit\n", plan["action"], url, clone)
		})
		return nil
	}

	if !exists {
		if err := os.MkdirAll(filepath.Dir(clone), 0o755); err != nil {
			return err
		}
		if _, err := git("", "clone", "--quiet", "--", url, clone); err != nil {
			return err
		}
	} else if _, err := git(clone, "fetch", "--quiet", "--prune", "origin"); err != nil {
		return err
	}
	head, err := git(clone, "rev-parse", "--verify", "refs/remotes/origin/HEAD^{commit}")
	if err != nil {
		return err
	}
	head = strings.TrimSpace(head)
	if _, err := git(clone, "checkout", "--quiet", "--detach", head); err != nil {
		return err
	}

	st := &state{RepoURL: url, Commit: head, SyncedAt: time.Now().UTC().Format(time.RFC3339)}
	if old, _, err := loadState(); err == nil {
		st.Previous = old.Previous
		if old.Commit != head {
			st.Previous = old.Commit
		}
	}
	if err := saveState(sf, st); err != nil {
		return err
	}
	out.emit(st, func(w io.Writer) {
		fmt.Fprintf(w, "pinned %s at %s\n", url, st.Commit)
		if st.Previous != "" {
			fmt.Fprintf(w, "previous pin %s (xalgo changes compares the two)\n", st.Previous)
		}
	})
	return nil
}

func cmdStatus(args []string, out *output) error {
	fs, format := newFlags("status")
	if _, err := parse(fs, format, args); err != nil {
		return err
	}
	st, clone, err := loadState()
	if err != nil {
		return err
	}
	head, err := git(clone, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	date, _ := git(clone, "log", "-1", "--format=%cI", st.Commit)
	res := map[string]any{
		"clone":       clone,
		"repo_url":    st.RepoURL,
		"commit":      st.Commit,
		"commit_date": strings.TrimSpace(date),
		"previous":    st.Previous,
		"synced_at":   st.SyncedAt,
		"checked_out": strings.TrimSpace(head) == st.Commit,
	}
	out.emit(res, func(w io.Writer) {
		fmt.Fprintf(w, "clone     %s\nrepo      %s\npinned    %s (%s)\n", clone, st.RepoURL, st.Commit, res["commit_date"])
		if st.Previous != "" {
			fmt.Fprintf(w, "previous  %s\n", st.Previous)
		}
		fmt.Fprintf(w, "synced    %s\n", st.SyncedAt)
		if !res["checked_out"].(bool) {
			fmt.Fprintln(w, "warning: the clone is not at the pinned commit; run xalgo sync")
		}
	})
	return nil
}
