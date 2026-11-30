// Command findings serves a small database of findings: problems found in
// the code (security holes, billing errors, correctness bugs and so on), each
// with the evidence for it.
//
// Findings are Markdown files in a git repository, one directory each:
//
//	findings/F0001/finding.md          header fields, then the summary
//	findings/F0001/evidence/0001.md    one file per evidence entry, add-only
//
// Every write goes through this server, which commits it with the writer as
// the author, so the repository is the history. The search index is rebuilt
// from the files at start and kept in memory.
//
// Callers are identified by headers the exe.dev platform sets and strips:
// agents on other VMs arrive through a VM-to-VM integration with
// X-Exedev-Source-Vm, and people arrive through the private HTTPS proxy with
// X-ExeDev-Email. Anything else is refused.
package main

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML []byte

var (
	listen = flag.String("listen", ":8000", "address to serve on")
	dbDir  = flag.String("db", "", "the findings git repository (default ~/findings-db)")
)

var (
	idRE    = regexp.MustCompile(`^F[0-9]{4,}$`)
	areaRE  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	wordRE  = regexp.MustCompile(`[a-z0-9_]+`)
	levels  = []string{"critical", "high", "medium", "low", "info"}
	states  = []string{"suspected", "confirmed", "refuted", "filed", "fixed", "wontfix", "duplicate"}
	kinds   = []string{"read", "ran", "verified", "refuted", "note", "filed", "fixed"}
	listKey = map[string]bool{"refs": true, "links": true, "related": true, "tags": true}
)

// Finding is one finding. Rev changes on every write; an edit that carries
// an older Rev is refused, so two writers can't silently overwrite each other.
type Finding struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Area      string     `json:"area"`
	Severity  string     `json:"severity"`
	Status    string     `json:"status"`
	Repo      string     `json:"repo,omitempty"`
	Refs      []string   `json:"refs"`
	Links     []string   `json:"links"`
	Related   []string   `json:"related"`
	Tags      []string   `json:"tags"`
	Source    string     `json:"source,omitempty"`
	Created   string     `json:"created"`
	CreatedBy string     `json:"created_by"`
	Updated   string     `json:"updated"`
	UpdatedBy string     `json:"updated_by"`
	Summary   string     `json:"summary"`
	Evidence  []Evidence `json:"evidence"`
	Rev       string     `json:"rev"`
}

type Evidence struct {
	N    int    `json:"n"`
	At   string `json:"at"`
	By   string `json:"by"`
	Kind string `json:"kind"`
	Body string `json:"body"`
}

type store struct {
	dir string
	mu  sync.Mutex
	all map[string]*Finding
}

func main() {
	flag.Parse()
	if *dbDir == "" {
		home, _ := os.UserHomeDir()
		*dbDir = filepath.Join(home, "findings-db")
	}
	s, err := open(*dbDir)
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if who(r) == "" {
			http.Error(w, "sign in through exe.dev", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	mux.HandleFunc("GET /api/me", s.auth(func(w http.ResponseWriter, r *http.Request, by string) {
		writeJSON(w, map[string]any{"who": by, "areas": s.areas(), "severities": levels, "statuses": states, "kinds": kinds})
	}))
	mux.HandleFunc("GET /api/findings", s.auth(s.list))
	mux.HandleFunc("POST /api/findings", s.auth(s.create))
	mux.HandleFunc("GET /api/findings/{id}", s.auth(s.get))
	mux.HandleFunc("PATCH /api/findings/{id}", s.auth(s.edit))
	mux.HandleFunc("POST /api/findings/{id}/evidence", s.auth(s.addEvidence))
	mux.HandleFunc("GET /api/findings/{id}/history", s.auth(s.history))
	log.Printf("findings on %s, %d findings in %s", *listen, len(s.all), s.dir)
	log.Fatal(http.ListenAndServe(*listen, mux))
}

// who names the caller: "vm:NAME" for an agent, an email for a person.
// The platform sets X-Exedev-Source-Vm only on the VM-to-VM path and strips
// it everywhere else, so it wins over an email header a VM might send.
func who(r *http.Request) string {
	if vm := r.Header.Get("X-Exedev-Source-Vm"); vm != "" {
		return "vm:" + vm
	}
	return r.Header.Get("X-ExeDev-Email")
}

func (s *store) auth(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		by := who(r)
		if by == "" {
			httpError(w, http.StatusUnauthorized, "no caller identity: use the findings integration from a VM, or the web page")
			return
		}
		h(w, r, by)
	}
}

// --- storage ---

func open(dir string) (*store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "findings"), 0o755); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		if out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
			return nil, fmt.Errorf("git init: %v: %s", err, out)
		}
	}
	s := &store{dir: dir, all: map[string]*Finding{}}
	ents, err := os.ReadDir(filepath.Join(dir, "findings"))
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if !e.IsDir() || !idRE.MatchString(e.Name()) {
			continue
		}
		f, err := s.load(e.Name())
		if err != nil {
			return nil, fmt.Errorf("%s: %v", e.Name(), err)
		}
		s.all[f.ID] = f
	}
	return s, nil
}

func (s *store) path(id string, parts ...string) string {
	return filepath.Join(append([]string{s.dir, "findings", id}, parts...)...)
}

// readDoc splits a file into its header fields and body.
func readDoc(path string) (map[string]string, map[string][]string, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, "", err
	}
	text := string(b)
	if !strings.HasPrefix(text, "---\n") {
		return nil, nil, "", errors.New("no header")
	}
	head, body, ok := strings.Cut(text[4:], "\n---\n")
	if !ok {
		return nil, nil, "", errors.New("unterminated header")
	}
	fields, lists := map[string]string{}, map[string][]string{}
	var cur string
	sc := bufio.NewScanner(strings.NewReader(head))
	for sc.Scan() {
		line := sc.Text()
		if item, ok := strings.CutPrefix(line, "- "); ok && cur != "" {
			lists[cur] = append(lists[cur], item)
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if listKey[k] {
			cur = k
			lists[k] = lists[k]
			continue
		}
		cur = ""
		fields[k] = v
	}
	return fields, lists, strings.TrimLeft(body, "\n"), nil
}

func (s *store) load(id string) (*Finding, error) {
	h, l, body, err := readDoc(s.path(id, "finding.md"))
	if err != nil {
		return nil, err
	}
	f := &Finding{
		ID: id, Title: h["title"], Area: h["area"], Severity: h["severity"], Status: h["status"],
		Repo: h["repo"], Source: h["source"], Created: h["created"], CreatedBy: h["created_by"],
		Updated: h["updated"], UpdatedBy: h["updated_by"], Rev: h["rev"],
		Refs: nonNil(l["refs"]), Links: nonNil(l["links"]), Related: nonNil(l["related"]), Tags: nonNil(l["tags"]),
		Summary: strings.TrimSpace(body), Evidence: []Evidence{},
	}
	ents, _ := os.ReadDir(s.path(id, "evidence"))
	for _, e := range ents {
		name := strings.TrimSuffix(e.Name(), ".md")
		n, err := strconv.Atoi(name)
		if err != nil || e.IsDir() {
			continue
		}
		h, _, body, err := readDoc(s.path(id, "evidence", e.Name()))
		if err != nil {
			return nil, fmt.Errorf("evidence %s: %v", e.Name(), err)
		}
		f.Evidence = append(f.Evidence, Evidence{N: n, At: h["at"], By: h["by"], Kind: h["kind"], Body: strings.TrimSpace(body)})
	}
	sort.Slice(f.Evidence, func(i, j int) bool { return f.Evidence[i].N < f.Evidence[j].N })
	return f, nil
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (s *store) writeFinding(f *Finding) error {
	var b strings.Builder
	b.WriteString("---\n")
	for _, kv := range [][2]string{
		{"title", f.Title}, {"area", f.Area}, {"severity", f.Severity}, {"status", f.Status},
		{"repo", f.Repo}, {"source", f.Source}, {"created", f.Created}, {"created_by", f.CreatedBy},
		{"updated", f.Updated}, {"updated_by", f.UpdatedBy}, {"rev", f.Rev},
	} {
		if kv[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", kv[0], oneLine(kv[1]))
		}
	}
	for _, kl := range []struct {
		k string
		v []string
	}{{"refs", f.Refs}, {"links", f.Links}, {"related", f.Related}, {"tags", f.Tags}} {
		if len(kl.v) > 0 {
			fmt.Fprintf(&b, "%s:\n", kl.k)
			for _, v := range kl.v {
				fmt.Fprintf(&b, "- %s\n", oneLine(v))
			}
		}
	}
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(f.Summary))
	b.WriteString("\n")
	if err := os.MkdirAll(s.path(f.ID, "evidence"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(s.path(f.ID, "finding.md"), []byte(b.String()), 0o644)
}

func (s *store) writeEvidence(id string, e Evidence) error {
	body := fmt.Sprintf("---\nat: %s\nby: %s\nkind: %s\n---\n\n%s\n", e.At, oneLine(e.By), e.Kind, strings.TrimSpace(e.Body))
	p := s.path(id, "evidence", fmt.Sprintf("%04d.md", e.N))
	if _, err := os.Stat(p); err == nil {
		return fmt.Errorf("evidence %d already exists", e.N)
	}
	return os.WriteFile(p, []byte(body), 0o644)
}

// commit records the finding's directory with the caller as the author.
func (s *store) commit(id, by, msg string) error {
	name, email := by, by
	if vm, ok := strings.CutPrefix(by, "vm:"); ok {
		name, email = vm, vm+"@vm.findings"
	}
	cmds := [][]string{
		{"add", "-A", "--", filepath.Join("findings", id)},
		{"-c", "user.name=findings", "-c", "user.email=findings@localhost", "commit", "-q",
			"--author", fmt.Sprintf("%s <%s>", name, email), "-m", id + ": " + msg},
	}
	for _, c := range cmds {
		if out, err := exec.Command("git", append([]string{"-C", s.dir}, c...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", c[0], err, out)
		}
	}
	return nil
}

func (s *store) nextID() string {
	max := 0
	for id := range s.all {
		if n, err := strconv.Atoi(id[1:]); err == nil && n > max {
			max = n
		}
	}
	return fmt.Sprintf("F%04d", max+1)
}

func (s *store) areas() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{"security": true, "billing": true, "correctness": true, "performance": true, "reliability": true}
	for _, f := range s.all {
		seen[f.Area] = true
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func rev() string { return strconv.FormatInt(time.Now().UnixNano(), 36) }

// --- search ---

func (f *Finding) text() string {
	var b strings.Builder
	for _, x := range []string{f.ID, f.Title, f.Area, f.Severity, f.Status, f.Repo, f.Source, f.CreatedBy, f.Summary} {
		b.WriteString(x)
		b.WriteByte('\n')
	}
	for _, l := range [][]string{f.Refs, f.Links, f.Related, f.Tags} {
		b.WriteString(strings.Join(l, "\n"))
		b.WriteByte('\n')
	}
	for _, e := range f.Evidence {
		b.WriteString(e.By + "\n" + e.Body + "\n")
	}
	return strings.ToLower(b.String())
}

// match scores f against the query: every term (or "quoted phrase") must
// appear somewhere; hits in the title count more.
func (f *Finding) match(terms []string) int {
	if len(terms) == 0 {
		return 1
	}
	text, title := f.text(), strings.ToLower(f.Title+" "+f.ID)
	score := 0
	for _, t := range terms {
		n := strings.Count(text, t)
		if n == 0 {
			return 0
		}
		score += n
		if strings.Contains(title, t) {
			score += 10
		}
	}
	return score
}

func parseQuery(q string) []string {
	var terms []string
	q = strings.ToLower(q)
	for {
		i := strings.IndexByte(q, '"')
		if i < 0 {
			break
		}
		j := strings.IndexByte(q[i+1:], '"')
		if j < 0 {
			break
		}
		if p := strings.TrimSpace(q[i+1 : i+1+j]); p != "" {
			terms = append(terms, p)
		}
		q = q[:i] + " " + q[i+2+j:]
	}
	return append(terms, strings.Fields(q)...)
}

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range wordRE.FindAllString(strings.ToLower(s), -1) {
		if len(w) > 3 {
			m[w] = true
		}
	}
	return m
}

// similar finds existing findings that may be the same problem: a shared
// code path in refs, or titles and summaries with many words in common.
func (s *store) similar(f *Finding) []Hit {
	refFiles := map[string]bool{}
	for _, r := range f.Refs {
		refFiles[refFile(r)] = true
	}
	tw, sw := words(f.Title), words(f.Summary)
	var hits []Hit
	for _, o := range s.all {
		score := 0.0
		why := ""
		for _, r := range o.Refs {
			if refFiles[refFile(r)] {
				score += 0.5
				why = "same file: " + refFile(r)
				break
			}
		}
		score += overlap(tw, words(o.Title)) + 0.5*overlap(sw, words(o.Summary))
		if score >= 0.45 {
			if why == "" {
				why = "similar wording"
			}
			h := hit(o, 0)
			h.Why = why
			h.Score = score
			hits = append(hits, h)
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > 5 {
		hits = hits[:5]
	}
	return hits
}

func refFile(r string) string {
	r, _, _ = strings.Cut(r, "@")
	r, _, _ = strings.Cut(r, ":")
	return strings.TrimSpace(r)
}

func overlap(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	n := 0
	for w := range a {
		if b[w] {
			n++
		}
	}
	return float64(n) / float64(min(len(a), len(b)))
}

// --- handlers ---

type Hit struct {
	ID        string  `json:"id"`
	Title     string  `json:"title"`
	Area      string  `json:"area"`
	Severity  string  `json:"severity"`
	Status    string  `json:"status"`
	Updated   string  `json:"updated"`
	CreatedBy string  `json:"created_by"`
	Evidence  int     `json:"evidence"`
	Links     int     `json:"links"`
	Score     float64 `json:"score,omitempty"`
	Why       string  `json:"why,omitempty"`
}

func hit(f *Finding, score int) Hit {
	return Hit{ID: f.ID, Title: f.Title, Area: f.Area, Severity: f.Severity, Status: f.Status,
		Updated: f.Updated, CreatedBy: f.CreatedBy, Evidence: len(f.Evidence), Links: len(f.Links), Score: float64(score)}
}

func sevRank(s string) int {
	for i, l := range levels {
		if l == s {
			return i
		}
	}
	return len(levels)
}

func (s *store) list(w http.ResponseWriter, r *http.Request, _ string) {
	q := r.URL.Query()
	terms := parseQuery(q.Get("q"))
	filter := func(key, v string) bool {
		want := q[key]
		if len(want) == 0 || (len(want) == 1 && want[0] == "") {
			return true
		}
		for _, x := range want {
			for _, y := range strings.Split(x, ",") {
				if y == v {
					return true
				}
			}
		}
		return false
	}
	s.mu.Lock()
	var hits []Hit
	for _, f := range s.all {
		if !filter("area", f.Area) || !filter("status", f.Status) || !filter("severity", f.Severity) {
			continue
		}
		if sc := f.match(terms); sc > 0 {
			hits = append(hits, hit(f, sc))
		}
	}
	s.mu.Unlock()
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if len(terms) > 0 && a.Score != b.Score {
			return a.Score > b.Score
		}
		if q.Get("sort") == "severity" && sevRank(a.Severity) != sevRank(b.Severity) {
			return sevRank(a.Severity) < sevRank(b.Severity)
		}
		return a.Updated > b.Updated
	})
	total := len(hits)
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n < len(hits) {
		hits = hits[:n]
	}
	if hits == nil {
		hits = []Hit{}
	}
	writeJSON(w, map[string]any{"total": total, "findings": hits})
}

func (s *store) get(w http.ResponseWriter, r *http.Request, _ string) {
	s.mu.Lock()
	f := s.all[r.PathValue("id")]
	s.mu.Unlock()
	if f == nil {
		httpError(w, http.StatusNotFound, "no finding %s", r.PathValue("id"))
		return
	}
	writeJSON(w, f)
}

type createReq struct {
	Title    string   `json:"title"`
	Area     string   `json:"area"`
	Severity string   `json:"severity"`
	Status   string   `json:"status"`
	Repo     string   `json:"repo"`
	Summary  string   `json:"summary"`
	Refs     []string `json:"refs"`
	Links    []string `json:"links"`
	Related  []string `json:"related"`
	Tags     []string `json:"tags"`
	Source   string   `json:"source"`
	Created  string   `json:"created"` // when it was first found, for imports
	Evidence []struct {
		Kind string `json:"kind"`
		Body string `json:"body"`
		By   string `json:"by"` // for imports: who found it originally
		At   string `json:"at"`
	} `json:"evidence"`
	// Force creates it even when similar findings exist. Without it, the
	// server answers 409 with the similar ones, so a caller has to look.
	Force bool `json:"force"`
}

func oneOf(v string, set []string) bool {
	for _, x := range set {
		if v == x {
			return true
		}
	}
	return false
}

func checkFields(area, severity, status string) error {
	if !areaRE.MatchString(area) {
		return fmt.Errorf("area %q: a short lowercase word, like security, billing or correctness", area)
	}
	if !oneOf(severity, levels) {
		return fmt.Errorf("severity %q: one of %s", severity, strings.Join(levels, ", "))
	}
	if !oneOf(status, states) {
		return fmt.Errorf("status %q: one of %s", status, strings.Join(states, ", "))
	}
	return nil
}

func clean(l []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, x := range l {
		x = oneLine(x)
		if x != "" && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func validTime(t string) bool {
	_, err := time.Parse(time.RFC3339, t)
	return err == nil
}

func (s *store) create(w http.ResponseWriter, r *http.Request, by string) {
	var req createReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	if req.Status == "" {
		req.Status = "suspected"
	}
	req.Title = oneLine(req.Title)
	if req.Title == "" || strings.TrimSpace(req.Summary) == "" {
		httpError(w, http.StatusBadRequest, "a finding needs a title and a summary")
		return
	}
	if err := checkFields(req.Area, req.Severity, req.Status); err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	t := now()
	created := t
	if req.Created != "" {
		if !validTime(req.Created) {
			httpError(w, http.StatusBadRequest, "created: an RFC 3339 time")
			return
		}
		created = req.Created
	}
	f := &Finding{
		Title: req.Title, Area: req.Area, Severity: req.Severity, Status: req.Status, Repo: oneLine(req.Repo),
		Refs: clean(req.Refs), Links: clean(req.Links), Related: clean(req.Related), Tags: clean(req.Tags),
		Source: oneLine(req.Source), Created: created, CreatedBy: by, Updated: t, UpdatedBy: by,
		Summary: strings.TrimSpace(req.Summary), Evidence: []Evidence{}, Rev: rev(),
	}
	for i, e := range req.Evidence {
		if !oneOf(e.Kind, kinds) {
			httpError(w, http.StatusBadRequest, "evidence kind %q: one of %s", e.Kind, strings.Join(kinds, ", "))
			return
		}
		if strings.TrimSpace(e.Body) == "" {
			httpError(w, http.StatusBadRequest, "evidence %d is empty", i+1)
			return
		}
		eb, at := by, t
		if e.By != "" {
			eb = oneLine(e.By) + " (recorded by " + by + ")"
		}
		if e.At != "" {
			if !validTime(e.At) {
				httpError(w, http.StatusBadRequest, "evidence at: an RFC 3339 time")
				return
			}
			at = e.At
		}
		f.Evidence = append(f.Evidence, Evidence{N: i + 1, At: at, By: eb, Kind: e.Kind, Body: e.Body})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sim := s.similar(f); len(sim) > 0 && !req.Force {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{
			"error":   "these findings look similar; add evidence to one of them, or create with force if it's a different problem",
			"similar": sim,
		})
		return
	}
	f.ID = s.nextID()
	if err := s.writeFinding(f); err != nil {
		httpError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	for _, e := range f.Evidence {
		if err := s.writeEvidence(f.ID, e); err != nil {
			httpError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	}
	if err := s.commit(f.ID, by, "new: "+f.Title); err != nil {
		httpError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.all[f.ID] = f
	writeJSON(w, f)
}

type editReq struct {
	Rev      string    `json:"rev"`
	Title    *string   `json:"title"`
	Area     *string   `json:"area"`
	Severity *string   `json:"severity"`
	Status   *string   `json:"status"`
	Repo     *string   `json:"repo"`
	Summary  *string   `json:"summary"`
	Refs     *[]string `json:"refs"`
	Links    *[]string `json:"links"`
	Related  *[]string `json:"related"`
	Tags     *[]string `json:"tags"`
	// Add* append to a list without needing its current contents.
	AddRefs    []string `json:"add_refs"`
	AddLinks   []string `json:"add_links"`
	AddRelated []string `json:"add_related"`
	AddTags    []string `json:"add_tags"`
	Note       string   `json:"note"` // why, for the commit message
}

func (s *store) edit(w http.ResponseWriter, r *http.Request, by string) {
	var req editReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.all[id]
	if old == nil {
		httpError(w, http.StatusNotFound, "no finding %s", id)
		return
	}
	// Replacing the summary or a whole list needs the rev it was based on.
	if (req.Summary != nil || req.Refs != nil || req.Links != nil || req.Related != nil || req.Tags != nil) && req.Rev == "" {
		httpError(w, http.StatusBadRequest, "replacing the summary or a list needs the rev you read it at")
		return
	}
	if req.Rev != "" && req.Rev != old.Rev {
		httpError(w, http.StatusConflict, "%s changed since rev %s (now %s, by %s); read it again", id, req.Rev, old.Rev, old.UpdatedBy)
		return
	}
	f := *old
	var changed []string
	set := func(name string, dst *string, v *string) {
		if v != nil && oneLine(*v) != *dst {
			*dst = oneLine(*v)
			changed = append(changed, name)
		}
	}
	set("title", &f.Title, req.Title)
	set("area", &f.Area, req.Area)
	set("severity", &f.Severity, req.Severity)
	set("status", &f.Status, req.Status)
	set("repo", &f.Repo, req.Repo)
	if req.Summary != nil && strings.TrimSpace(*req.Summary) != f.Summary {
		f.Summary = strings.TrimSpace(*req.Summary)
		changed = append(changed, "summary")
	}
	setList := func(name string, dst *[]string, v *[]string, add []string) {
		next := *dst
		if v != nil {
			next = *v
		}
		next = clean(append(append([]string{}, next...), add...))
		if strings.Join(next, "\n") != strings.Join(*dst, "\n") {
			*dst = next
			changed = append(changed, name)
		}
	}
	setList("refs", &f.Refs, req.Refs, req.AddRefs)
	setList("links", &f.Links, req.Links, req.AddLinks)
	setList("related", &f.Related, req.Related, req.AddRelated)
	setList("tags", &f.Tags, req.Tags, req.AddTags)
	if f.Title == "" || f.Summary == "" {
		httpError(w, http.StatusBadRequest, "a finding needs a title and a summary")
		return
	}
	if err := checkFields(f.Area, f.Severity, f.Status); err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	if len(changed) == 0 {
		writeJSON(w, old)
		return
	}
	f.Updated, f.UpdatedBy, f.Rev = now(), by, rev()
	if err := s.writeFinding(&f); err != nil {
		httpError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	msg := "edit " + strings.Join(changed, ", ")
	if req.Note != "" {
		msg += ": " + oneLine(req.Note)
	}
	if err := s.commit(id, by, msg); err != nil {
		s.writeFinding(old)
		httpError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.all[id] = &f
	writeJSON(w, &f)
}

func (s *store) addEvidence(w http.ResponseWriter, r *http.Request, by string) {
	var req struct {
		Kind   string `json:"kind"`
		Body   string `json:"body"`
		Status string `json:"status"` // optionally move the status in the same commit
		By     string `json:"by"`     // for imports: who learned it originally
		At     string `json:"at"`     // and when (RFC 3339)
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	if !oneOf(req.Kind, kinds) {
		httpError(w, http.StatusBadRequest, "kind %q: one of %s", req.Kind, strings.Join(kinds, ", "))
		return
	}
	if strings.TrimSpace(req.Body) == "" {
		httpError(w, http.StatusBadRequest, "evidence needs a body")
		return
	}
	if req.Status != "" && !oneOf(req.Status, states) {
		httpError(w, http.StatusBadRequest, "status %q: one of %s", req.Status, strings.Join(states, ", "))
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.all[id]
	if old == nil {
		httpError(w, http.StatusNotFound, "no finding %s", id)
		return
	}
	f := *old
	n := 1
	if len(f.Evidence) > 0 {
		n = f.Evidence[len(f.Evidence)-1].N + 1
	}
	e := Evidence{N: n, At: now(), By: by, Kind: req.Kind, Body: strings.TrimSpace(req.Body)}
	if req.By != "" {
		e.By = oneLine(req.By) + " (recorded by " + by + ")"
	}
	if req.At != "" {
		if !validTime(req.At) {
			httpError(w, http.StatusBadRequest, "at: an RFC 3339 time")
			return
		}
		e.At = req.At
	}
	if err := s.writeEvidence(id, e); err != nil {
		httpError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	f.Evidence = append(append([]Evidence{}, f.Evidence...), e)
	if req.Status != "" {
		f.Status = req.Status
	}
	f.Updated, f.UpdatedBy, f.Rev = now(), by, rev()
	msg := "evidence (" + req.Kind + ")"
	if req.Status != "" && req.Status != old.Status {
		msg += ", status " + req.Status
	}
	if err := s.writeFinding(&f); err == nil {
		err = s.commit(id, by, msg)
		if err != nil {
			s.writeFinding(old)
			os.Remove(s.path(id, "evidence", fmt.Sprintf("%04d.md", n)))
			httpError(w, http.StatusInternalServerError, "%v", err)
			return
		}
	} else {
		httpError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.all[id] = &f
	writeJSON(w, &f)
}

func (s *store) history(w http.ResponseWriter, r *http.Request, _ string) {
	id := r.PathValue("id")
	if !idRE.MatchString(id) {
		httpError(w, http.StatusNotFound, "no finding %s", id)
		return
	}
	out, err := exec.Command("git", "-C", s.dir, "log", "--format=%x1e%H%x1f%an%x1f%aI%x1f%s", "-p", "--", filepath.Join("findings", id)).Output()
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	type change struct {
		Commit string `json:"commit"`
		By     string `json:"by"`
		At     string `json:"at"`
		What   string `json:"what"`
		Diff   string `json:"diff"`
	}
	changes := []change{}
	for _, rec := range strings.Split(string(out), "\x1e") {
		if rec == "" {
			continue
		}
		head, diff, _ := strings.Cut(rec, "\n")
		p := strings.Split(head, "\x1f")
		if len(p) != 4 {
			continue
		}
		changes = append(changes, change{Commit: p[0][:12], By: p[1], At: p[2], What: p[3], Diff: strings.TrimSpace(diff)})
	}
	writeJSON(w, changes)
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, code int, format string, args ...any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf(format, args...)})
}
