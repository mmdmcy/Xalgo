package main

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// mode is a kind of grounded question: ask or why.
type mode struct {
	name   string
	system string
	// extra terms added to every query, with a lower weight, so that
	// retrieval leans towards the parts the mode is about.
	extra string
}

const groundingRules = `Rules:
- Use only the code snippets in the message. Do not use memory of other versions of X's or Twitter's code.
- Cite every claim with path:line or path:start-end exactly as the snippets show them, for example home-mixer/scorers/example.rs:42.
- Quote names (functions, constants, parameters, weights) exactly as they appear in the code.
- If the snippets do not answer the question, or answer only part of it, say so plainly and say what is missing. Do not guess.
- Weights in this code multiply predicted probabilities of actions, not raw engagement counts.
- Be short. Plain text, no headings.`

var askMode = mode{
	name: "ask",
	system: `You answer questions about X's open-source For You feed algorithm (the x-algorithm repository) from snippets of its source code.
` + groundingRules,
}

var whyMode = mode{
	name: "why",
	system: `A person describes what happened to one of their posts on X (for example low reach, or a post shown behind an interstitial).
Map that situation to the mechanisms in the snippets of X's open-source For You feed code: the action weights and scorers that set a post's rank, and the filters and visibility rules that hide, drop or label it.
Name each mechanism that could explain the situation, what in the code triggers it, and what the code does not show (for example the labels or model predictions that are computed outside this repository).
Never claim to know what happened to this particular post.
` + groundingRules,
	extra: "weight score scorer filter visibility interstitial label drop rule",
}

// citation is one path:line reference found in an answer.
type citation struct {
	Ref      string `json:"ref"`
	Verified bool   `json:"verified"`
}

type askResult struct {
	Mode      string     `json:"mode"`
	Question  string     `json:"question"`
	Commit    string     `json:"commit"`
	Provider  string     `json:"provider,omitempty"`
	Answer    string     `json:"answer,omitempty"`
	Citations []citation `json:"citations,omitempty"`
	Sources   []*chunk   `json:"sources"`
	Prompt    *prompt    `json:"prompt,omitempty"`
}

type prompt struct {
	System string `json:"system"`
	User   string `json:"user"`
}

func cmdAsk(args []string, out *output, m mode) error {
	fs, format := newFlags(m.name)
	k := fs.Int("k", 8, "number of code snippets to send")
	dry := fs.Bool("n", false, "show the prompt, call no model")
	pos, err := parse(fs, format, args)
	if err != nil {
		return err
	}
	q := joinArgs(pos)
	if q == "" {
		return usageErr("%s needs a question in quotes", m.name)
	}
	if *k < 1 {
		return usageErr("-k must be at least 1")
	}
	var p *provider
	if !*dry {
		if p, err = configuredProvider(); err != nil {
			return err
		}
	}

	own := parseQuery(q, 1)
	terms := own
	if m.extra != "" {
		seen := map[string]bool{}
		for _, t := range own {
			seen[t.term] = true
		}
		for _, t := range parseQuery(m.extra, 0.3) {
			if !seen[t.term] {
				terms = append(terms, t)
			}
		}
	}
	res, err := searchPinned(terms, *k)
	if err != nil {
		return err
	}
	if !relevant(res.Hits, own) {
		return errorf("nothing_found", "try other words, or look with: xalgo search \"TERMS\"",
			"the code at %s has nothing that matches %q, so there is no grounded answer", short(res.Commit), q)
	}

	r := &askResult{Mode: m.name, Question: q, Commit: res.Commit, Sources: res.Hits}
	pr := &prompt{System: m.system, User: userMessage(q, res)}
	if *dry {
		r.Prompt = pr
		out.emit(r, func(w io.Writer) {
			fmt.Fprintf(w, "--- system ---\n%s\n--- user ---\n%s", pr.System, pr.User)
		})
		return nil
	}
	r.Provider = p.String()
	if r.Answer, err = p.complete(pr.System, pr.User); err != nil {
		return err
	}
	r.Citations = checkCitations(r.Answer, res.Hits)
	out.emit(r, func(w io.Writer) {
		fmt.Fprintln(w, r.Answer)
		fmt.Fprintf(w, "\nSources (x-algorithm at %s):\n", short(r.Commit))
		for _, c := range r.Sources {
			fmt.Fprintf(w, "  %s:%d-%d\n", c.Path, c.Start, c.End)
		}
		var bad []string
		for _, c := range r.Citations {
			if !c.Verified {
				bad = append(bad, c.Ref)
			}
		}
		if len(r.Citations) == 0 {
			fmt.Fprintln(w, "\nwarning: the answer cites no path:line")
		} else if len(bad) > 0 {
			fmt.Fprintf(w, "\nwarning: not in the snippets sent: %s\n", strings.Join(bad, ", "))
		}
	})
	return nil
}

// relevant reports whether the best hit matches enough of the question's
// own terms: two, or one for a one-term question.
func relevant(hits []*chunk, own []queryTerm) bool {
	need := min(2, len(own))
	if need == 0 {
		return false
	}
	mine := map[string]bool{}
	for _, t := range own {
		mine[t.term] = true
	}
	for _, c := range hits {
		got := 0
		for _, t := range c.Terms {
			if mine[t] {
				got++
			}
		}
		if got >= need {
			return true
		}
	}
	return false
}

func userMessage(q string, res *searchResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Question: %s\n\nCode snippets from x-algorithm at commit %s, each line prefixed with its line number:\n\n", q, res.Commit)
	for _, c := range res.Hits {
		fmt.Fprintf(&b, "=== %s:%d-%d ===\n%s\n", c.Path, c.Start, c.End, c.numbered())
	}
	return b.String()
}

var citeRe = regexp.MustCompile(`([A-Za-z0-9_][A-Za-z0-9_./-]*\.[A-Za-z0-9]+):(\d+)(?:-(\d+))?`)

// checkCitations finds the path:line references in an answer and marks
// those that fall inside a snippet that was sent.
func checkCitations(answer string, hits []*chunk) []citation {
	var out []citation
	seen := map[string]bool{}
	for _, m := range citeRe.FindAllStringSubmatch(answer, -1) {
		if seen[m[0]] {
			continue
		}
		seen[m[0]] = true
		from, _ := strconv.Atoi(m[2])
		to := from
		if m[3] != "" {
			to, _ = strconv.Atoi(m[3])
		}
		ok := false
		for _, c := range hits {
			if c.Path == m[1] && from >= c.Start && to <= c.End && from <= to {
				ok = true
				break
			}
		}
		out = append(out, citation{Ref: m[0], Verified: ok})
	}
	return out
}
