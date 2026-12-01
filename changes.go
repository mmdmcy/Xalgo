package main

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

const (
	diffBudget    = 80 << 10 // bytes of patch sent to the model in all
	fileDiffLimit = 8 << 10  // bytes of patch per file
)

const changesSystem = `You explain what changed in X's open-source For You feed algorithm (the x-algorithm repository) between two commits, from the commit list, the changed files, the patch and the README's Notable Updates.
Write for a person who uses X, not for an engineer: what behaves differently now, and why it matters for which posts people see.
Group related files. Skip formatting-only and build-only changes in one line at the end.
Cite every claim with the file path, and path:line (line numbers of the newer version, from the hunk headers) where the patch shows the line.
Use only the material in the message. Where the patch was cut short, say that part is not shown.
Be short. Plain text, no headings.`

// fileChange is one changed file.
type fileChange struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
	Binary  bool   `json:"binary,omitempty"`
}

// update is one entry of the README's Notable Updates.
type update struct {
	Heading string `json:"heading"`
	Text    string `json:"text"`
	Changed bool   `json:"changed,omitempty"`
}

type changesResult struct {
	From         string       `json:"from"`
	To           string       `json:"to"`
	Commits      []string     `json:"commits"`
	Files        []fileChange `json:"files"`
	Updates      []update     `json:"notable_updates"`
	PatchOmitted []string     `json:"patch_omitted,omitempty"`
	Provider     string       `json:"provider,omitempty"`
	Summary      string       `json:"summary,omitempty"`
	Prompt       *prompt      `json:"prompt,omitempty"`
	patch        string
}

func cmdChanges(args []string, out *output) error {
	fs, format := newFlags("changes")
	dry := fs.Bool("n", false, "show the material, call no model")
	notable := fs.Bool("notable", false, "summarise only the README's Notable Updates")
	pos, err := parse(fs, format, args)
	if err != nil {
		return err
	}
	if len(pos) > 2 {
		return usageErr("changes takes at most two commits: FROM and TO")
	}
	st, clone, err := loadState()
	if err != nil {
		return err
	}
	from, to := st.Previous, st.Commit
	if len(pos) > 0 {
		from = pos[0]
	}
	if len(pos) > 1 {
		to = pos[1]
	}
	if from == "" {
		return errorf("no_previous_pin", "name a commit, for example: xalgo changes HEAD~20",
			"there is only one pin so far, so there is nothing to compare with")
	}
	if from, err = resolve(clone, from); err != nil {
		return err
	}
	if to, err = resolve(clone, to); err != nil {
		return err
	}

	r, err := collectChanges(clone, from, to, *notable)
	if err != nil {
		return err
	}
	if len(r.Commits) == 0 && len(r.Files) == 0 {
		out.emit(r, func(w io.Writer) {
			fmt.Fprintf(w, "no changes between %s and %s\n", short(from), short(to))
		})
		return nil
	}
	var p *provider
	if !*dry {
		if p, err = configuredProvider(); err != nil {
			return err
		}
	}
	pr := &prompt{System: changesSystem, User: r.material(*notable)}
	if *dry {
		r.Prompt = pr
		out.emit(r, func(w io.Writer) { fmt.Fprint(w, pr.User) })
		return nil
	}
	r.Provider = p.String()
	if r.Summary, err = p.complete(pr.System, pr.User); err != nil {
		return err
	}
	out.emit(r, func(w io.Writer) {
		fmt.Fprintln(w, r.Summary)
		fmt.Fprintf(w, "\n%s..%s: %d commits, %d files changed\n", short(from), short(to), len(r.Commits), len(r.Files))
		if len(r.PatchOmitted) > 0 {
			fmt.Fprintf(w, "patch not sent for: %s\n", strings.Join(r.PatchOmitted, ", "))
		}
	})
	return nil
}

func collectChanges(clone, from, to string, notableOnly bool) (*changesResult, error) {
	r := &changesResult{From: from, To: to, Commits: []string{}, Files: []fileChange{}, Updates: []update{}}
	log, err := git(clone, "log", "--format=%h %cs %s", from+".."+to)
	if err != nil {
		return nil, err
	}
	r.Commits = append(r.Commits, nonEmpty(strings.Split(log, "\n"))...)
	r.Updates = newUpdates(readmeAt(clone, from), readmeAt(clone, to))
	if notableOnly {
		return r, nil
	}

	stat, err := git(clone, "diff", "--numstat", "--no-renames", from, to)
	if err != nil {
		return nil, err
	}
	for _, l := range nonEmpty(strings.Split(stat, "\n")) {
		f := strings.SplitN(l, "\t", 3)
		if len(f) != 3 {
			continue
		}
		fc := fileChange{Path: f[2], Binary: f[0] == "-"}
		fc.Added, _ = strconv.Atoi(f[0])
		fc.Deleted, _ = strconv.Atoi(f[1])
		r.Files = append(r.Files, fc)
	}

	patch, err := git(clone, "diff", "--no-renames", "--unified=3", from, to)
	if err != nil {
		return nil, err
	}
	// Source files go first and tests, fixtures and golden files last;
	// within each, smaller patches first, so that the budget covers as
	// many files as it can.
	parts := nonEmpty(strings.Split(patch, "\ndiff --git "))
	for i, part := range parts {
		if !strings.HasPrefix(part, "diff --git ") {
			parts[i] = "diff --git " + part
		}
	}
	sort.SliceStable(parts, func(i, j int) bool {
		ti, tj := isTestPath(patchPath(parts[i])), isTestPath(patchPath(parts[j]))
		if ti != tj {
			return tj
		}
		return min(len(parts[i]), fileDiffLimit) < min(len(parts[j]), fileDiffLimit)
	})
	var b strings.Builder
	for _, part := range parts {
		path := patchPath(part)
		switch {
		case strings.Contains(part, "\nBinary files "), skipExts[strings.ToLower(extOf(path))]:
			r.PatchOmitted = append(r.PatchOmitted, path+" (binary or data)")
			continue
		case b.Len()+min(len(part), fileDiffLimit) > diffBudget:
			r.PatchOmitted = append(r.PatchOmitted, path+" (over the patch budget)")
			continue
		case len(part) > fileDiffLimit:
			part = part[:fileDiffLimit] + "\n[... rest of this file's patch not shown ...]"
			r.PatchOmitted = append(r.PatchOmitted, path+" (cut short)")
		}
		b.WriteString(part)
		b.WriteString("\n")
	}
	r.patch = b.String()
	return r, nil
}

// material is the text sent to the model.
func (r *changesResult) material(notableOnly bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "x-algorithm from %s to %s.\n\nCommits (%d):\n", r.From, r.To, len(r.Commits))
	for _, c := range r.Commits {
		fmt.Fprintf(&b, "  %s\n", c)
	}
	b.WriteString("\nNotable Updates added or changed in README.md:\n")
	if len(r.Updates) == 0 {
		b.WriteString("  none\n")
	}
	for _, u := range r.Updates {
		fmt.Fprintf(&b, "### %s\n%s\n\n", u.Heading, u.Text)
	}
	if notableOnly {
		return b.String()
	}
	fmt.Fprintf(&b, "\nChanged files (%d):\n", len(r.Files))
	for _, f := range r.Files {
		if f.Binary {
			fmt.Fprintf(&b, "  %s (binary)\n", f.Path)
		} else {
			fmt.Fprintf(&b, "  %s +%d -%d\n", f.Path, f.Added, f.Deleted)
		}
	}
	if len(r.PatchOmitted) > 0 {
		b.WriteString("\nPatch not shown for:\n")
		for _, p := range r.PatchOmitted {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}
	fmt.Fprintf(&b, "\nPatch:\n%s", r.patch)
	return b.String()
}

// readmeAt returns README.md at a commit, or "" when it has none.
func readmeAt(clone, commit string) string {
	s, err := git(clone, "show", commit+":README.md")
	if err != nil {
		return ""
	}
	return s
}

// notableUpdates parses the "## Notable Updates" section of a README into
// its "### " entries, in order.
func notableUpdates(readme string) []update {
	var out []update
	in := false
	var cur *update
	for _, l := range strings.Split(readme, "\n") {
		switch {
		case strings.HasPrefix(l, "## "):
			in = strings.EqualFold(strings.TrimSpace(l[3:]), "Notable Updates")
			cur = nil
		case in && strings.HasPrefix(l, "### "):
			out = append(out, update{Heading: strings.TrimSpace(l[4:])})
			cur = &out[len(out)-1]
		case in && cur != nil:
			cur.Text += l + "\n"
		}
	}
	for i := range out {
		out[i].Text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(out[i].Text), "---"))
	}
	return out
}

// newUpdates returns the entries of the newer README that the older one
// lacks or words differently.
func newUpdates(older, newer string) []update {
	old := map[string]string{}
	for _, u := range notableUpdates(older) {
		old[u.Heading] = u.Text
	}
	out := []update{}
	for _, u := range notableUpdates(newer) {
		text, ok := old[u.Heading]
		if !ok || text != u.Text {
			u.Changed = ok
			out = append(out, u)
		}
	}
	return out
}

// isTestPath reports whether a path looks like a test, fixture or golden
// file.
func isTestPath(path string) bool {
	p := strings.ToLower(path)
	for _, w := range []string{"test", "fixture", "golden", "testdata"} {
		if strings.Contains(p, w) {
			return true
		}
	}
	return false
}

func patchPath(part string) string {
	first, _, _ := strings.Cut(part, "\n")
	if i := strings.LastIndex(first, " b/"); i >= 0 {
		return first[i+3:]
	}
	return first
}

func extOf(path string) string {
	if i := strings.LastIndex(path, "."); i >= 0 && !strings.Contains(path[i:], "/") {
		return path[i:]
	}
	return ""
}

func nonEmpty(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
