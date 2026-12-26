package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/errcode"
	skillassets "github.com/no7mks/mdf/skills/mdf"
)

var (
	refLinkRe = regexp.MustCompile(`\[(pr#\d+|mr!\d+)\]\((?:<)?(https?://[^)\s>]+)(?:>)?\)`)
	slotRe    = regexp.MustCompile(`\{\{MDF_([A-Z0-9_]+)\}\}`)
	groupIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

// ChangelogRef is a verified PR/MR link extracted from a CHANGELOG entry.
type ChangelogRef struct {
	Label string
	URL   string
}

// ChangelogEntry is a numbered top-level entry (e.g. "Added#1") from a CHANGELOG version section.
type ChangelogEntry struct {
	ID       string
	Category string
	Text     string
	Infra    bool
	Refs     []ChangelogRef
}

// RenderNotesOptions provides page header metadata for offline HTML rendering.
type RenderNotesOptions struct {
	Version  string // e.g. "v1.2.0" or "1.2.0"
	Date     string // e.g. "2026-12-26"
	Previous string // e.g. "v1.1.0" or "无"
}

type noteMaterial struct {
	Project       string
	Audience      string
	Title         string
	Subtitle      string
	Summary       string
	Groups        []noteGroup
	Prerequisites []notePrereq
	Excluded      []noteExcluded
	Checklist     []noteCheck
	Glossary      []noteTerm
}

type noteGroup struct {
	ID    string
	Label string
	Cards []noteCard
}

type noteCard struct {
	Title       string
	Analogy     string
	Before      string
	After       string
	Tip         string
	HasBusiness bool
	Category    string
	Hot         bool
	Infra       bool
	Search      string
	Entries     []ChangelogEntry
}

type notePrereq struct {
	Label  string
	Detail string
}

type noteExcluded struct {
	Title  string
	Reason string
}

type noteCheck struct {
	Title    string
	Priority string
	Steps    string
	Expect   string
}

type noteTerm struct {
	Term       string
	Definition string
}

// ParseChangelogEntries numbers every top-level entry in sec as "<Category>#<N>".
func ParseChangelogEntries(sec changelog.Section) ([]ChangelogEntry, error) {
	allowed := make(map[string]bool, len(changelog.AllowedCategories))
	for _, c := range changelog.AllowedCategories {
		allowed[c] = true
	}

	var problems []string
	if len(sec.DirectItems) > 0 {
		problems = append(problems, "CHANGELOG version section contains uncategorized items outside ### subsections")
	}

	counts := make(map[string]int)
	var entries []ChangelogEntry
	for _, sub := range sec.Subsections {
		if !allowed[sub.Name] {
			problems = append(problems, fmt.Sprintf("unsupported CHANGELOG category %q", sub.Name))
			continue
		}
		for _, raw := range sub.Items {
			text := strings.TrimSpace(raw)
			if text == "" {
				continue
			}
			if strings.Contains(text, "{{MDF_") {
				problems = append(problems, fmt.Sprintf("CHANGELOG entry under %s contains template slot marker", sub.Name))
			}
			counts[sub.Name]++
			id := fmt.Sprintf("%s#%d", sub.Name, counts[sub.Name])
			trimmed := strings.TrimLeft(text, " \t")
			infra := strings.HasPrefix(trimmed, "**[运维]") || strings.HasPrefix(trimmed, "[运维]")
			var refs []ChangelogRef
			for _, m := range refLinkRe.FindAllStringSubmatch(text, -1) {
				if len(m) == 3 {
					refs = append(refs, ChangelogRef{Label: m[1], URL: m[2]})
				}
			}
			entries = append(entries, ChangelogEntry{
				ID:       id,
				Category: sub.Name,
				Text:     text,
				Infra:    infra,
				Refs:     refs,
			})
		}
	}
	if len(problems) > 0 {
		return nil, errcode.New(ErrReleaseNotesInvalid, strings.Join(problems, "; "))
	}
	if len(entries) == 0 {
		return nil, errcode.New(ErrReleaseNotesInvalid, "CHANGELOG version section has no renderable entries")
	}
	return entries, nil
}

// RenderReleaseNotes validates release-notes.json against entries, renders the embedded warm-paper
// offline HTML template (#39), and runs AuditRenderedHTML before returning.
func RenderReleaseNotes(materialJSON []byte, entries []ChangelogEntry, opts RenderNotesOptions) (string, error) {
	if len(entries) == 0 {
		return "", errcode.New(ErrReleaseNotesInvalid, "CHANGELOG version section has no renderable entries")
	}
	mat, err := parseAndValidateMaterial(materialJSON, entries)
	if err != nil {
		return "", err
	}
	return renderMaterial(mat, entries, opts)
}

// RenderConciseReleaseNotes renders a clean offline single-card-per-entry page when no
// release-notes.json is supplied on explicit `mdf release-notes` invocation.
func RenderConciseReleaseNotes(entries []ChangelogEntry, opts RenderNotesOptions) (string, error) {
	if len(entries) == 0 {
		return "", errcode.New(ErrReleaseNotesInvalid, "CHANGELOG version section has no renderable entries")
	}
	cards := make([]noteCard, 0, len(entries))
	for _, e := range entries {
		title := e.Text
		if nl := strings.IndexByte(title, '\n'); nl >= 0 {
			title = title[:nl]
		}
		cards = append(cards, noteCard{
			Title:       strings.TrimSpace(title),
			HasBusiness: false,
			Category:    "changes",
			Hot:         false,
			Infra:       e.Infra,
			Search:      strings.ToLower(strings.Join(strings.Fields(e.Text), " ")),
			Entries:     []ChangelogEntry{e},
		})
	}
	mat := noteMaterial{
		Project:  "Release",
		Audience: "用户与运维人员",
		Title:    "版本更新说明",
		Subtitle: fmt.Sprintf("本版共 %d 条变更", len(entries)),
		Summary:  "展开技术原文可查看完整条目与相关链接。",
		Groups: []noteGroup{
			{ID: "changes", Label: "本版变更", Cards: cards},
		},
	}
	return renderMaterial(mat, entries, opts)
}

// --- Strict JSON validation ---

type rawMaterial struct {
	Project       string         `json:"project"`
	Audience      string         `json:"audience"`
	Title         string         `json:"title"`
	Subtitle      string         `json:"subtitle"`
	Summary       string         `json:"summary"`
	Groups        []rawGroup     `json:"groups"`
	Prerequisites []notePrereq   `json:"prerequisites"`
	Excluded      []noteExcluded `json:"excluded"`
	Checklist     []noteCheck    `json:"checklist"`
	Glossary      []noteTerm     `json:"glossary"`
}

type rawGroup struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	Cards []rawCard `json:"cards"`
}

type rawCard struct {
	Title   string   `json:"title"`
	Analogy string   `json:"analogy"`
	Before  string   `json:"before"`
	After   string   `json:"after"`
	Tip     string   `json:"tip"`
	Hot     *bool    `json:"hot"`
	Entries []string `json:"entries"`
}

func checkNoteText(val, label string, problems *[]string) string {
	s := strings.TrimSpace(val)
	if s == "" {
		*problems = append(*problems, label+" 必须是非空字符串")
		return ""
	}
	if strings.Contains(s, "{{MDF_") {
		*problems = append(*problems, label+" 含有模板槽")
		return ""
	}
	return s
}

func parseAndValidateMaterial(rawJSON []byte, entries []ChangelogEntry) (noteMaterial, error) {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return noteMaterial{}, errcode.New(ErrReleaseNotesInvalid, "release-notes.json 必须是合法 JSON 对象")
	}
	var raw rawMaterial
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return noteMaterial{}, errcode.New(ErrReleaseNotesInvalid, fmt.Sprintf("release-notes.json 校验失败: %v", err))
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return noteMaterial{}, errcode.New(ErrReleaseNotesInvalid, "release-notes.json 包含多余尾随内容")
	}

	var problems []string
	byID := make(map[string]ChangelogEntry, len(entries))
	for _, e := range entries {
		if strings.Contains(e.Text, "{{MDF_") {
			problems = append(problems, e.ID+" 含有模板槽")
		}
		byID[e.ID] = e
	}

	mat := noteMaterial{
		Project:  checkNoteText(raw.Project, "project", &problems),
		Audience: checkNoteText(raw.Audience, "audience", &problems),
		Title:    checkNoteText(raw.Title, "title", &problems),
		Subtitle: checkNoteText(raw.Subtitle, "subtitle", &problems),
		Summary:  checkNoteText(raw.Summary, "summary", &problems),
	}

	if len(raw.Groups) == 0 {
		problems = append(problems, "groups 必须是非空列表")
	}
	used := make(map[string]bool, len(entries))
	seenGroups := make(map[string]bool, len(raw.Groups))
	for gi, g := range raw.Groups {
		gLabel := fmt.Sprintf("groups[%d]", gi+1)
		gid := checkNoteText(g.ID, gLabel+".id", &problems)
		if gid != "" && !groupIDRe.MatchString(gid) {
			problems = append(problems, gLabel+".id 必须是小写短横线")
		}
		if gid == "all" || gid == "hot" {
			problems = append(problems, gLabel+".id 不能使用保留名 all 或 hot")
		}
		if gid != "" {
			if seenGroups[gid] {
				problems = append(problems, gLabel+".id 重复")
			}
			seenGroups[gid] = true
		}
		gTitle := checkNoteText(g.Label, gLabel+".label", &problems)
		if len(g.Cards) == 0 {
			problems = append(problems, gLabel+".cards 必须是非空列表")
		}
		cards := make([]noteCard, 0, len(g.Cards))
		for ci, c := range g.Cards {
			cLabel := fmt.Sprintf("%s.cards[%d]", gLabel, ci+1)
			if len(c.Entries) == 0 {
				problems = append(problems, cLabel+".entries 必须是非空列表")
			}
			var picked []ChangelogEntry
			allInfra := true
			for _, ref := range c.Entries {
				ent, found := byID[ref]
				if !found {
					problems = append(problems, fmt.Sprintf("%s 引用了未知条目 %s", cLabel, ref))
					allInfra = false
					continue
				}
				if used[ref] {
					problems = append(problems, fmt.Sprintf("条目 %s 被重复引用", ref))
					continue
				}
				used[ref] = true
				picked = append(picked, ent)
				if !ent.Infra {
					allInfra = false
				}
			}
			hot := false
			if c.Hot == nil {
				problems = append(problems, cLabel+".hot 必须是布尔值")
			} else {
				hot = *c.Hot
			}
			title := checkNoteText(c.Title, cLabel+".title", &problems)
			analogy := checkNoteText(c.Analogy, cLabel+".analogy", &problems)
			before := checkNoteText(c.Before, cLabel+".before", &problems)
			after := checkNoteText(c.After, cLabel+".after", &problems)
			tip := checkNoteText(c.Tip, cLabel+".tip", &problems)
			searchParts := []string{title, analogy, before, after, tip}
			for _, ent := range picked {
				searchParts = append(searchParts, ent.Text)
				for _, r := range ent.Refs {
					searchParts = append(searchParts, r.Label)
				}
			}
			cards = append(cards, noteCard{
				Title: title, Analogy: analogy, Before: before, After: after, Tip: tip,
				HasBusiness: true, Category: gid, Hot: hot,
				Infra:   len(picked) > 0 && allInfra,
				Search:  strings.ToLower(strings.Join(strings.Fields(strings.Join(searchParts, " ")), " ")),
				Entries: picked,
			})
		}
		mat.Groups = append(mat.Groups, noteGroup{ID: gid, Label: gTitle, Cards: cards})
	}

	var missing []string
	for _, e := range entries {
		if !used[e.ID] {
			missing = append(missing, e.ID)
		}
	}
	if len(missing) > 0 {
		problems = append(problems, "未覆盖条目 "+strings.Join(missing, ", "))
	}

	for i, p := range raw.Prerequisites {
		lbl := fmt.Sprintf("prerequisites[%d]", i+1)
		mat.Prerequisites = append(mat.Prerequisites, notePrereq{
			Label:  checkNoteText(p.Label, lbl+".label", &problems),
			Detail: checkNoteText(p.Detail, lbl+".detail", &problems),
		})
	}
	for i, x := range raw.Excluded {
		lbl := fmt.Sprintf("excluded[%d]", i+1)
		mat.Excluded = append(mat.Excluded, noteExcluded{
			Title:  checkNoteText(x.Title, lbl+".title", &problems),
			Reason: checkNoteText(x.Reason, lbl+".reason", &problems),
		})
	}
	for i, c := range raw.Checklist {
		lbl := fmt.Sprintf("checklist[%d]", i+1)
		prio := checkNoteText(c.Priority, lbl+".priority", &problems)
		if prio != "P0" && prio != "P1" && prio != "P2" {
			problems = append(problems, lbl+".priority 必须是 P0、P1 或 P2")
		}
		mat.Checklist = append(mat.Checklist, noteCheck{
			Title:    checkNoteText(c.Title, lbl+".title", &problems),
			Priority: prio,
			Steps:    checkNoteText(c.Steps, lbl+".steps", &problems),
			Expect:   checkNoteText(c.Expect, lbl+".expect", &problems),
		})
	}
	for i, t := range raw.Glossary {
		lbl := fmt.Sprintf("glossary[%d]", i+1)
		mat.Glossary = append(mat.Glossary, noteTerm{
			Term:       checkNoteText(t.Term, lbl+".term", &problems),
			Definition: checkNoteText(t.Definition, lbl+".definition", &problems),
		})
	}

	if len(problems) > 0 {
		return noteMaterial{}, errcode.New(ErrReleaseNotesInvalid, strings.Join(problems, "; "))
	}
	return mat, nil
}

// --- Template rendering ---

func templateSpan(text, name string) (start, stop int, inner string, err error) {
	begin := "<!-- {{MDF_" + name + "_BEGIN}} -->"
	end := "<!-- {{MDF_" + name + "_END}} -->"
	s := strings.Index(text, begin)
	if s < 0 {
		return 0, 0, "", errcode.New(ErrReleaseNotesInvalid, fmt.Sprintf("template missing %s BEGIN marker", name))
	}
	e := strings.Index(text[s:], end)
	if e < 0 {
		return 0, 0, "", errcode.New(ErrReleaseNotesInvalid, fmt.Sprintf("template missing %s END marker", name))
	}
	e += s
	in := strings.Trim(text[s+len(begin):e], "\n")
	return s, e + len(end), in, nil
}

func templateDrop(text, name string) (string, error) {
	s, e, _, err := templateSpan(text, name)
	if err != nil {
		return "", err
	}
	return text[:s] + text[e:], nil
}

func templateExpand[T any](text, name string, rows []T, fill func(string, T) (string, error)) (string, error) {
	s, e, inner, err := templateSpan(text, name)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		rendered, err := fill(inner, row)
		if err != nil {
			return "", err
		}
		parts = append(parts, rendered)
	}
	return text[:s] + strings.Join(parts, "\n") + text[e:], nil
}

func templateKeep(text, name string) (string, error) {
	s, e, inner, err := templateSpan(text, name)
	if err != nil {
		return "", err
	}
	return text[:s] + inner + text[e:], nil
}

func templateOptionalNavSection[T any](text, nav, section, item string, rows []T, fill func(string, T) (string, error)) (string, error) {
	if len(rows) == 0 {
		var err error
		if text, err = templateDrop(text, section); err != nil {
			return "", err
		}
		return templateDrop(text, nav)
	}
	var err error
	if text, err = templateKeep(text, nav); err != nil {
		return "", err
	}
	if text, err = templateKeep(text, section); err != nil {
		return "", err
	}
	return templateExpand(text, item, rows, fill)
}

func templateSectionOrEmpty[T any](text, item, empty string, rows []T, fill func(string, T) (string, error)) (string, error) {
	if len(rows) == 0 {
		var err error
		if text, err = templateDrop(text, item); err != nil {
			return "", err
		}
		return templateKeep(text, empty)
	}
	var err error
	if text, err = templateDrop(text, empty); err != nil {
		return "", err
	}
	return templateExpand(text, item, rows, fill)
}

func templatePut(text string, values map[string]string) (string, error) {
	var missingErr error
	out := slotRe.ReplaceAllStringFunc(text, func(match string) string {
		if missingErr != nil {
			return match
		}
		key := match[len("{{MDF_") : len(match)-len("}}")]
		val, ok := values[key]
		if !ok {
			missingErr = errcode.New(ErrReleaseNotesInvalid, fmt.Sprintf("template slot %s has no value", key))
			return match
		}
		return val
	})
	if missingErr != nil {
		return "", missingErr
	}
	return out, nil
}

func esc(s string) string {
	return html.EscapeString(s)
}

func renderMaterial(mat noteMaterial, entries []ChangelogEntry, opts RenderNotesOptions) (string, error) {
	version := strings.TrimSpace(opts.Version)
	if version != "" && !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	previous := strings.TrimSpace(opts.Previous)
	if previous == "" || previous == "none" {
		previous = "无"
	}
	date := strings.TrimSpace(opts.Date)

	var allCards []noteCard
	hotCount := 0
	infraCount := 0
	for _, g := range mat.Groups {
		for _, c := range g.Cards {
			allCards = append(allCards, c)
			if c.Hot {
				hotCount++
			}
			if c.Infra {
				infraCount++
			}
		}
	}

	type kv struct{ k, v string }
	kpis := []kv{
		{"原版条目", fmt.Sprintf("%d", len(entries))},
		{"业务卡片", fmt.Sprintf("%d", len(allCards))},
		{"重点必看", fmt.Sprintf("%d", hotCount)},
		{"纯运维", fmt.Sprintf("%d", infraCount)},
	}

	page := string(skillassets.ReleaseNotesHTML)
	var err error

	page, err = templateExpand(page, "KPI", kpis, func(inner string, row kv) (string, error) {
		return templatePut(inner, map[string]string{
			"KPI_LABEL": esc(row.k),
			"KPI_VALUE": esc(row.v),
		})
	})
	if err != nil {
		return "", err
	}

	page, err = templateExpand(page, "TAB", mat.Groups, func(inner string, g noteGroup) (string, error) {
		return templatePut(inner, map[string]string{
			"THEME_ID":    esc(g.ID),
			"THEME_LABEL": esc(g.Label),
			"THEME_COUNT": fmt.Sprintf("%d", len(g.Cards)),
		})
	})
	if err != nil {
		return "", err
	}

	page, err = templateExpand(page, "GROUP", mat.Groups, func(inner string, g noteGroup) (string, error) {
		block, err := templateExpand(inner, "CARD", g.Cards, renderCard)
		if err != nil {
			return "", err
		}
		return templatePut(block, map[string]string{
			"THEME_ID":    esc(g.ID),
			"THEME_LABEL": esc(g.Label),
		})
	})
	if err != nil {
		return "", err
	}

	if page, err = templateOptionalNavSection(page, "PREREQ_NAV", "PREREQ_SECTION", "PREREQ", mat.Prerequisites, func(inner string, r notePrereq) (string, error) {
		return templatePut(inner, map[string]string{"PREREQ_LABEL": esc(r.Label), "PREREQ_DETAIL": esc(r.Detail)})
	}); err != nil {
		return "", err
	}
	if page, err = templateOptionalNavSection(page, "EXCLUDED_NAV", "EXCLUDED_SECTION", "EXCLUDED", mat.Excluded, func(inner string, r noteExcluded) (string, error) {
		return templatePut(inner, map[string]string{"EXCLUDED_TITLE": esc(r.Title), "EXCLUDED_REASON": esc(r.Reason)})
	}); err != nil {
		return "", err
	}

	prioClasses := map[string]string{"P0": "badge-danger", "P1": "badge-warn", "P2": "badge-neutral"}
	checkIdx := 0
	if page, err = templateSectionOrEmpty(page, "CHECK", "CHECK_EMPTY", mat.Checklist, func(inner string, c noteCheck) (string, error) {
		checkIdx++
		return templatePut(inner, map[string]string{
			"CHECK_ID":             fmt.Sprintf("QA-%02d", checkIdx),
			"CHECK_PRIORITY":       esc(c.Priority),
			"CHECK_PRIORITY_CLASS": prioClasses[c.Priority],
			"CHECK_TITLE":          esc(c.Title),
			"CHECK_STEPS":          esc(c.Steps),
			"CHECK_EXPECT":         esc(c.Expect),
		})
	}); err != nil {
		return "", err
	}
	if page, err = templateSectionOrEmpty(page, "TERM", "TERM_EMPTY", mat.Glossary, func(inner string, t noteTerm) (string, error) {
		return templatePut(inner, map[string]string{"TERM": esc(t.Term), "TERM_DEFINITION": esc(t.Definition)})
	}); err != nil {
		return "", err
	}

	pageTitle := strings.TrimSpace(mat.Project + " " + version + " 版本说明")
	page, err = templatePut(page, map[string]string{
		"PAGE_TITLE":  esc(pageTitle),
		"PROJECT":     esc(mat.Project),
		"VERSION":     esc(version),
		"DATE":        esc(date),
		"PREVIOUS":    esc(previous),
		"AUDIENCE":    esc(mat.Audience),
		"HEADING":     esc(mat.Title),
		"SUBTITLE":    esc(mat.Subtitle),
		"SUMMARY":     esc(mat.Summary),
		"CARD_TOTAL":  fmt.Sprintf("%d", len(allCards)),
		"HOT_TOTAL":   fmt.Sprintf("%d", hotCount),
		"ENTRY_TOTAL": fmt.Sprintf("%d", len(entries)),
		"CHECK_TOTAL": fmt.Sprintf("%d", len(mat.Checklist)),
	})
	if err != nil {
		return "", err
	}

	if slotRe.MatchString(page) {
		return "", errcode.New(ErrReleaseNotesInvalid, "rendered release notes HTML contains residual template slots")
	}
	if !strings.HasSuffix(page, "\n") {
		page += "\n"
	}
	if err := AuditRenderedHTML(page, entries); err != nil {
		return "", err
	}
	return page, nil
}

func renderCard(inner string, c noteCard) (string, error) {
	var biz []noteCard
	if c.HasBusiness {
		biz = []noteCard{c}
	}
	block, err := templateExpand(inner, "BUSINESS", biz, func(body string, row noteCard) (string, error) {
		return templatePut(body, map[string]string{
			"CARD_ANALOGY": esc(row.Analogy),
			"CARD_BEFORE":  esc(row.Before),
			"CARD_AFTER":   esc(row.After),
			"CARD_TIP":     esc(row.Tip),
		})
	})
	if err != nil {
		return "", err
	}
	block, err = templateExpand(block, "ENTRY", c.Entries, func(eInner string, e ChangelogEntry) (string, error) {
		eBlock, err := templateExpand(eInner, "REF", e.Refs, func(rInner string, ref ChangelogRef) (string, error) {
			return templatePut(rInner, map[string]string{
				"REF_URL":   esc(ref.URL),
				"REF_LABEL": esc(ref.Label),
			})
		})
		if err != nil {
			return "", err
		}
		return templatePut(eBlock, map[string]string{
			"ENTRY_ID":       esc(e.ID),
			"ENTRY_CATEGORY": esc(e.Category),
			"ENTRY_TEXT":     esc(e.Text),
		})
	})
	if err != nil {
		return "", err
	}
	hotStr := "false"
	if c.Hot {
		hotStr = "true"
	}
	infraStr := "false"
	if c.Infra {
		infraStr = "true"
	}
	return templatePut(block, map[string]string{
		"CARD_CATEGORY": esc(c.Category),
		"CARD_HOT":      hotStr,
		"CARD_INFRA":    infraStr,
		"CARD_SEARCH":   esc(c.Search),
		"CARD_TITLE":    esc(c.Title),
		"ENTRY_COUNT":   fmt.Sprintf("%d", len(c.Entries)),
	})
}

// --- Zero-external-link, DOM & 100% verbatim coverage self-audit ---

type auditedCard struct {
	category string
	hot      string
	infra    string
	search   string
	drawers  int
	entries  [][2]string
}

// AuditRenderedHTML verifies zero automatic external resources, strict card DOM structure,
// interactive controls, and 100% verbatim CHANGELOG entry coverage.
func AuditRenderedHTML(page string, entries []ChangelogEntry) error {
	if slotRe.MatchString(page) {
		return errcode.New(ErrReleaseNotesInvalid, "HTML audit failed: residual {{MDF_*}} marker")
	}

	var (
		problems []string
		cards    []*auditedCard
		curCard  *auditedCard
		artDepth int
		curEntID string
		inPre    bool
		preBuf   strings.Builder
		styleBuf strings.Builder
	)

	for i := 0; i < len(page); {
		lt := strings.IndexByte(page[i:], '<')
		if lt < 0 {
			if inPre {
				preBuf.WriteString(page[i:])
			}
			break
		}
		if lt > 0 && inPre {
			preBuf.WriteString(page[i : i+lt])
		}
		i += lt
		if strings.HasPrefix(page[i:], "<!--") {
			if end := strings.Index(page[i+4:], "-->"); end >= 0 {
				i += 4 + end + 3
				continue
			}
			break
		}
		if strings.HasPrefix(page[i:], "<!") {
			if gt := strings.IndexByte(page[i:], '>'); gt >= 0 {
				i += gt + 1
				continue
			}
			break
		}
		gt := findTagEnd(page, i+1)
		if gt < 0 {
			break
		}
		rawTag := strings.TrimSpace(page[i+1 : gt])
		i = gt + 1
		if rawTag == "" {
			continue
		}
		if rawTag[0] == '/' {
			switch strings.ToLower(strings.TrimSpace(rawTag[1:])) {
			case "pre":
				if inPre {
					if curCard != nil {
						curCard.entries = append(curCard.entries, [2]string{curEntID, html.UnescapeString(preBuf.String())})
					}
					inPre = false
					preBuf.Reset()
				}
			case "article":
				if artDepth > 0 {
					artDepth--
					if artDepth == 0 {
						curCard = nil
					}
				}
			}
			continue
		}

		tag, attrs := parseStartTag(rawTag)
		hasClass := func(want string) bool {
			for _, f := range strings.Fields(attrs["class"]) {
				if f == want {
					return true
				}
			}
			return false
		}
		switch tag {
		case "link", "iframe", "object", "embed", "base":
			problems = append(problems, "forbidden-tag:"+tag)
		case "script", "style":
			if tag == "script" && strings.TrimSpace(attrs["src"]) != "" {
				problems = append(problems, "external-script")
			}
			closer := "</" + tag + ">"
			if closeIdx := strings.Index(strings.ToLower(page[i:]), closer); closeIdx >= 0 {
				if tag == "style" {
					styleBuf.WriteString(page[i : i+closeIdx])
				}
				i += closeIdx + len(closer)
			}
		case "img", "audio", "video", "source":
			if strings.TrimSpace(attrs["src"]) != "" {
				problems = append(problems, "external-"+tag)
			}
		case "a":
			href := strings.TrimSpace(attrs["href"])
			isHTTP := strings.HasPrefix(href, "https://") || strings.HasPrefix(href, "http://")
			if href != "" && !isHTTP && !strings.HasPrefix(href, "#") {
				problems = append(problems, "local-link")
			}
			if isHTTP && !hasClass("ref") {
				problems = append(problems, "bare-link")
			}
		case "article":
			if hasClass("card-item") {
				artDepth++
				curCard = &auditedCard{
					category: attrs["data-category"],
					hot:      attrs["data-hot"],
					infra:    attrs["data-infra"],
					search:   attrs["data-search"],
				}
				cards = append(cards, curCard)
			} else if artDepth > 0 {
				artDepth++
			}
		case "details":
			if curCard != nil && hasClass("tech-drawer") {
				curCard.drawers++
			}
		case "li":
			if v := attrs["data-entry"]; v != "" {
				curEntID = v
			}
		case "pre":
			if hasClass("entry-text") {
				inPre = true
				preBuf.Reset()
			}
		}
	}

	if css := strings.ToLower(styleBuf.String()); strings.Contains(css, "@import") || strings.Contains(css, "url(") {
		problems = append(problems, "style-import")
	}

	var found [][2]string
	for _, c := range cards {
		if (c.hot != "true" && c.hot != "false") || (c.infra != "true" && c.infra != "false") {
			problems = append(problems, "card-flag")
		}
		if c.category == "" || c.search == "" || c.drawers != 1 {
			problems = append(problems, "card-dom")
		}
		found = append(found, c.entries...)
	}

	byID := make(map[string]string, len(entries))
	wantIDs := make([]string, 0, len(entries))
	for _, e := range entries {
		byID[e.ID] = e.Text
		wantIDs = append(wantIDs, e.ID)
	}
	gotIDs := make([]string, 0, len(found))
	for _, f := range found {
		gotIDs = append(gotIDs, f[0])
	}
	sort.Strings(wantIDs)
	sort.Strings(gotIDs)
	if len(wantIDs) != len(gotIDs) || strings.Join(wantIDs, "\x00") != strings.Join(gotIDs, "\x00") {
		problems = append(problems, "coverage")
	} else {
		for _, f := range found {
			if want, ok := byID[f[0]]; !ok || f[1] != want {
				problems = append(problems, "entry-text")
				break
			}
		}
	}

	for _, marker := range []string{
		`id="search"`, `id="hide-infra"`, `id="toggle-tech"`, `id="empty"`,
		`id="checklist"`, `id="glossary"`, `data-filter="all"`, `data-filter="hot"`,
		`id="btn-theme"`, `id="btn-export-md"`, `id="btn-reset-qa"`, `id="qa-progress"`,
		fmt.Sprintf("覆盖全部 %d 条原版更新", len(entries)),
	} {
		if !strings.Contains(page, marker) {
			problems = append(problems, "missing-control:"+marker)
		}
	}

	if len(problems) > 0 {
		return errcode.New(ErrReleaseNotesInvalid, "release notes HTML audit failed: "+strings.Join(problems, ", "))
	}
	return nil
}

func findTagEnd(s string, start int) int {
	var quote byte
	for i := start; i < len(s); i++ {
		if c := s[i]; quote != 0 {
			if c == quote {
				quote = 0
			}
		} else if c == '"' || c == '\'' {
			quote = c
		} else if c == '>' {
			return i
		}
	}
	return -1
}

func parseStartTag(raw string) (string, map[string]string) {
	raw = strings.TrimSuffix(strings.TrimSpace(raw), "/")
	skipSpace := func(i int) int {
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		return i
	}
	i := 0
	for i < len(raw) && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
		i++
	}
	tag := strings.ToLower(raw[:i])
	attrs := make(map[string]string)
	for i = skipSpace(i); i < len(raw); i = skipSpace(i) {
		kStart := i
		for i < len(raw) && raw[i] != '=' && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
			i++
		}
		key := strings.ToLower(raw[kStart:i])
		if i = skipSpace(i); i >= len(raw) || raw[i] != '=' {
			attrs[key] = ""
			continue
		}
		if i = skipSpace(i + 1); i >= len(raw) {
			attrs[key] = ""
			break
		}
		if raw[i] == '"' || raw[i] == '\'' {
			q := raw[i]
			i++
			vStart := i
			for i < len(raw) && raw[i] != q {
				i++
			}
			attrs[key] = html.UnescapeString(raw[vStart:i])
			if i < len(raw) {
				i++
			}
		} else {
			vStart := i
			for i < len(raw) && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
				i++
			}
			attrs[key] = html.UnescapeString(raw[vStart:i])
		}
	}
	return tag, attrs
}
