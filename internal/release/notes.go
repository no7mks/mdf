package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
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
	markerRe  = regexp.MustCompile(`\{\{MDF_[A-Z0-9_]+\}\}`)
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

func decodeStrictObject(raw []byte, allowed map[string]bool, label string, problems *[]string) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		*problems = append(*problems, label+" 必须是对象")
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		*problems = append(*problems, fmt.Sprintf("%s JSON 语法错误: %v", label, err))
		return nil, false
	}
	var extra []string
	for k := range obj {
		if !allowed[k] {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		*problems = append(*problems, fmt.Sprintf("%s 含未知字段 %s", label, strings.Join(extra, ", ")))
		return nil, false
	}
	return obj, true
}

func requireString(obj map[string]json.RawMessage, key, label string, problems *[]string) string {
	raw, ok := obj[key]
	if !ok {
		*problems = append(*problems, label+" 必须是非空字符串")
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		*problems = append(*problems, label+" 必须是非空字符串")
		return ""
	}
	s = strings.TrimSpace(s)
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
	var problems []string
	if !json.Valid(rawJSON) {
		return noteMaterial{}, errcode.New(ErrReleaseNotesInvalid, "release-notes.json 不是合法 JSON")
	}
	for _, e := range entries {
		if strings.Contains(e.Text, "{{MDF_") {
			problems = append(problems, e.ID+" 含有模板槽")
		}
	}

	materialKeys := map[string]bool{
		"project": true, "audience": true, "title": true, "subtitle": true, "summary": true,
		"groups": true, "prerequisites": true, "excluded": true, "checklist": true, "glossary": true,
	}
	groupKeys := map[string]bool{"id": true, "label": true, "cards": true}
	cardKeys := map[string]bool{"title": true, "analogy": true, "before": true, "after": true, "tip": true, "hot": true, "entries": true}
	prereqKeys := map[string]bool{"label": true, "detail": true}
	excludedKeys := map[string]bool{"title": true, "reason": true}
	checkKeys := map[string]bool{"title": true, "priority": true, "steps": true, "expect": true}
	termKeys := map[string]bool{"term": true, "definition": true}

	root, ok := decodeStrictObject(rawJSON, materialKeys, "release-notes.json", &problems)
	if !ok {
		return noteMaterial{}, errcode.New(ErrReleaseNotesInvalid, strings.Join(problems, "; "))
	}

	byID := make(map[string]ChangelogEntry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	used := make(map[string]bool, len(entries))
	seenGroups := make(map[string]bool)

	var mat noteMaterial
	mat.Project = requireString(root, "project", "project", &problems)
	mat.Audience = requireString(root, "audience", "audience", &problems)
	mat.Title = requireString(root, "title", "title", &problems)
	mat.Subtitle = requireString(root, "subtitle", "subtitle", &problems)
	mat.Summary = requireString(root, "summary", "summary", &problems)

	var rawGroups []json.RawMessage
	if gRaw, exists := root["groups"]; !exists || json.Unmarshal(gRaw, &rawGroups) != nil || len(rawGroups) == 0 {
		problems = append(problems, "groups 必须是非空列表")
	}

	for gi, gRaw := range rawGroups {
		gLabel := fmt.Sprintf("groups[%d]", gi+1)
		gObj, gOK := decodeStrictObject(gRaw, groupKeys, gLabel, &problems)
		if !gOK {
			continue
		}
		gid := requireString(gObj, "id", gLabel+".id", &problems)
		if gid != "" && !groupIDRe.MatchString(gid) {
			problems = append(problems, gLabel+".id 必须是小写短横线")
		}
		if gid == "all" || gid == "hot" {
			problems = append(problems, gLabel+".id 不能使用保留名 all 或 hot")
		}
		if gid != "" && seenGroups[gid] {
			problems = append(problems, gLabel+".id 重复")
		}
		if gid != "" {
			seenGroups[gid] = true
		}
		gTitle := requireString(gObj, "label", gLabel+".label", &problems)

		var rawCards []json.RawMessage
		if cRaw, exists := gObj["cards"]; !exists || json.Unmarshal(cRaw, &rawCards) != nil || len(rawCards) == 0 {
			problems = append(problems, gLabel+".cards 必须是非空列表")
		}

		cards := make([]noteCard, 0, len(rawCards))
		for ci, cRaw := range rawCards {
			cLabel := fmt.Sprintf("%s.cards[%d]", gLabel, ci+1)
			cObj, cOK := decodeStrictObject(cRaw, cardKeys, cLabel, &problems)
			if !cOK {
				continue
			}

			var refs []string
			if eRaw, exists := cObj["entries"]; !exists || json.Unmarshal(eRaw, &refs) != nil || len(refs) == 0 {
				problems = append(problems, cLabel+".entries 必须是非空列表")
			}
			var picked []ChangelogEntry
			allInfra := true
			for _, ref := range refs {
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

			var hot bool
			if hRaw, exists := cObj["hot"]; !exists || json.Unmarshal(hRaw, &hot) != nil {
				problems = append(problems, cLabel+".hot 必须是布尔值")
			}

			title := requireString(cObj, "title", cLabel+".title", &problems)
			analogy := requireString(cObj, "analogy", cLabel+".analogy", &problems)
			before := requireString(cObj, "before", cLabel+".before", &problems)
			after := requireString(cObj, "after", cLabel+".after", &problems)
			tip := requireString(cObj, "tip", cLabel+".tip", &problems)

			searchParts := []string{title, analogy, before, after, tip}
			for _, ent := range picked {
				searchParts = append(searchParts, ent.Text)
				for _, r := range ent.Refs {
					searchParts = append(searchParts, r.Label)
				}
			}
			search := strings.ToLower(strings.Join(strings.Fields(strings.Join(searchParts, " ")), " "))
			cards = append(cards, noteCard{
				Title:       title,
				Analogy:     analogy,
				Before:      before,
				After:       after,
				Tip:         tip,
				HasBusiness: true,
				Category:    gid,
				Hot:         hot,
				Infra:       len(picked) > 0 && allInfra,
				Search:      search,
				Entries:     picked,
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

	// Optional arrays
	if raw, ok := root["prerequisites"]; ok {
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			problems = append(problems, "prerequisites 必须是列表")
		} else {
			for i, item := range list {
				lbl := fmt.Sprintf("prerequisites[%d]", i+1)
				obj, ok := decodeStrictObject(item, prereqKeys, lbl, &problems)
				if !ok {
					continue
				}
				mat.Prerequisites = append(mat.Prerequisites, notePrereq{
					Label:  requireString(obj, "label", lbl+".label", &problems),
					Detail: requireString(obj, "detail", lbl+".detail", &problems),
				})
			}
		}
	}

	if raw, ok := root["excluded"]; ok {
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			problems = append(problems, "excluded 必须是列表")
		} else {
			for i, item := range list {
				lbl := fmt.Sprintf("excluded[%d]", i+1)
				obj, ok := decodeStrictObject(item, excludedKeys, lbl, &problems)
				if !ok {
					continue
				}
				mat.Excluded = append(mat.Excluded, noteExcluded{
					Title:  requireString(obj, "title", lbl+".title", &problems),
					Reason: requireString(obj, "reason", lbl+".reason", &problems),
				})
			}
		}
	}

	if raw, ok := root["checklist"]; ok {
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			problems = append(problems, "checklist 必须是列表")
		} else {
			for i, item := range list {
				lbl := fmt.Sprintf("checklist[%d]", i+1)
				obj, ok := decodeStrictObject(item, checkKeys, lbl, &problems)
				if !ok {
					continue
				}
				prio := requireString(obj, "priority", lbl+".priority", &problems)
				if prio != "P0" && prio != "P1" && prio != "P2" {
					problems = append(problems, lbl+".priority 必须是 P0、P1 或 P2")
				}
				mat.Checklist = append(mat.Checklist, noteCheck{
					Title:    requireString(obj, "title", lbl+".title", &problems),
					Priority: prio,
					Steps:    requireString(obj, "steps", lbl+".steps", &problems),
					Expect:   requireString(obj, "expect", lbl+".expect", &problems),
				})
			}
		}
	}

	if raw, ok := root["glossary"]; ok {
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			problems = append(problems, "glossary 必须是列表")
		} else {
			for i, item := range list {
				lbl := fmt.Sprintf("glossary[%d]", i+1)
				obj, ok := decodeStrictObject(item, termKeys, lbl, &problems)
				if !ok {
					continue
				}
				mat.Glossary = append(mat.Glossary, noteTerm{
					Term:       requireString(obj, "term", lbl+".term", &problems),
					Definition: requireString(obj, "definition", lbl+".definition", &problems),
				})
			}
		}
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

	// Optional prerequisites section
	if len(mat.Prerequisites) == 0 {
		page, err = templateDrop(page, "PREREQ_SECTION")
		if err != nil {
			return "", err
		}
		page, err = templateDrop(page, "PREREQ_NAV")
		if err != nil {
			return "", err
		}
	} else {
		page, err = templateExpand(page, "PREREQ_NAV", []struct{}{{}}, func(inner string, _ struct{}) (string, error) { return inner, nil })
		if err != nil {
			return "", err
		}
		page, err = templateExpand(page, "PREREQ_SECTION", []struct{}{{}}, func(inner string, _ struct{}) (string, error) { return inner, nil })
		if err != nil {
			return "", err
		}
		page, err = templateExpand(page, "PREREQ", mat.Prerequisites, func(inner string, r notePrereq) (string, error) {
			return templatePut(inner, map[string]string{
				"PREREQ_LABEL":  esc(r.Label),
				"PREREQ_DETAIL": esc(r.Detail),
			})
		})
		if err != nil {
			return "", err
		}
	}

	// Optional excluded section
	if len(mat.Excluded) == 0 {
		page, err = templateDrop(page, "EXCLUDED_SECTION")
		if err != nil {
			return "", err
		}
		page, err = templateDrop(page, "EXCLUDED_NAV")
		if err != nil {
			return "", err
		}
	} else {
		page, err = templateExpand(page, "EXCLUDED_NAV", []struct{}{{}}, func(inner string, _ struct{}) (string, error) { return inner, nil })
		if err != nil {
			return "", err
		}
		page, err = templateExpand(page, "EXCLUDED_SECTION", []struct{}{{}}, func(inner string, _ struct{}) (string, error) { return inner, nil })
		if err != nil {
			return "", err
		}
		page, err = templateExpand(page, "EXCLUDED", mat.Excluded, func(inner string, r noteExcluded) (string, error) {
			return templatePut(inner, map[string]string{
				"EXCLUDED_TITLE":  esc(r.Title),
				"EXCLUDED_REASON": esc(r.Reason),
			})
		})
		if err != nil {
			return "", err
		}
	}

	// Checklist (optional rows vs empty fallback)
	if len(mat.Checklist) > 0 {
		page, err = templateDrop(page, "CHECK_EMPTY")
		if err != nil {
			return "", err
		}
		type indexedCheck struct {
			idx int
			row noteCheck
		}
		rows := make([]indexedCheck, len(mat.Checklist))
		for i, c := range mat.Checklist {
			rows[i] = indexedCheck{idx: i + 1, row: c}
		}
		prioClasses := map[string]string{
			"P0": "badge-danger",
			"P1": "badge-warn",
			"P2": "badge-neutral",
		}
		page, err = templateExpand(page, "CHECK", rows, func(inner string, ic indexedCheck) (string, error) {
			return templatePut(inner, map[string]string{
				"CHECK_ID":             fmt.Sprintf("QA-%02d", ic.idx),
				"CHECK_PRIORITY":       esc(ic.row.Priority),
				"CHECK_PRIORITY_CLASS": prioClasses[ic.row.Priority],
				"CHECK_TITLE":          esc(ic.row.Title),
				"CHECK_STEPS":          esc(ic.row.Steps),
				"CHECK_EXPECT":         esc(ic.row.Expect),
			})
		})
		if err != nil {
			return "", err
		}
	} else {
		page, err = templateDrop(page, "CHECK")
		if err != nil {
			return "", err
		}
		page, err = templateExpand(page, "CHECK_EMPTY", []struct{}{{}}, func(inner string, _ struct{}) (string, error) { return inner, nil })
		if err != nil {
			return "", err
		}
	}

	// Glossary (optional rows vs empty fallback)
	if len(mat.Glossary) > 0 {
		page, err = templateDrop(page, "TERM_EMPTY")
		if err != nil {
			return "", err
		}
		page, err = templateExpand(page, "TERM", mat.Glossary, func(inner string, t noteTerm) (string, error) {
			return templatePut(inner, map[string]string{
				"TERM":            esc(t.Term),
				"TERM_DEFINITION": esc(t.Definition),
			})
		})
		if err != nil {
			return "", err
		}
	} else {
		page, err = templateDrop(page, "TERM")
		if err != nil {
			return "", err
		}
		page, err = templateExpand(page, "TERM_EMPTY", []struct{}{{}}, func(inner string, _ struct{}) (string, error) { return inner, nil })
		if err != nil {
			return "", err
		}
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

	if markerRe.MatchString(page) {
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

// AuditRenderedHTML verifies zero external links/resources, strict card DOM structure,
// interactive controls, and 100% verbatim CHANGELOG entry coverage.
func AuditRenderedHTML(page string, entries []ChangelogEntry) error {
	if markerRe.MatchString(page) {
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

	i := 0
	n := len(page)
	for i < n {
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

		// Comment <!-- ... -->
		if strings.HasPrefix(page[i:], "<!--") {
			end := strings.Index(page[i+4:], "-->")
			if end < 0 {
				break
			}
			i += 4 + end + 3
			continue
		}
		// Doctype <! ... >
		if strings.HasPrefix(page[i:], "<!") {
			gt := strings.IndexByte(page[i:], '>')
			if gt < 0 {
				break
			}
			i += gt + 1
			continue
		}

		// Find closing '>' respecting quotes inside tag attributes.
		gt := findTagEnd(page, i+1)
		if gt < 0 {
			break
		}
		rawTag := strings.TrimSpace(page[i+1 : gt])
		i = gt + 1
		if rawTag == "" {
			continue
		}

		// Closing tag
		if rawTag[0] == '/' {
			tag := strings.ToLower(strings.TrimSpace(rawTag[1:]))
			if tag == "pre" && inPre {
				if curCard != nil {
					curCard.entries = append(curCard.entries, [2]string{curEntID, html.UnescapeString(preBuf.String())})
				}
				inPre = false
				preBuf.Reset()
			}
			if tag == "article" && artDepth > 0 {
				artDepth--
				if artDepth == 0 {
					curCard = nil
				}
			}
			continue
		}

		tag, attrs := parseStartTag(rawTag)
		classes := classSet(attrs["class"])

		switch tag {
		case "link", "iframe", "object", "embed", "base":
			problems = append(problems, "forbidden-tag:"+tag)
		case "script":
			if strings.TrimSpace(attrs["src"]) != "" {
				problems = append(problems, "external-script")
			}
			// Skip raw JS body until </script>
			closeIdx := indexFold(page[i:], "</script>")
			if closeIdx >= 0 {
				i += closeIdx + len("</script>")
			}
			continue
		case "style":
			closeIdx := indexFold(page[i:], "</style>")
			if closeIdx >= 0 {
				styleBuf.WriteString(page[i : i+closeIdx])
				i += closeIdx + len("</style>")
			}
			continue
		case "img", "audio", "video", "source":
			if strings.TrimSpace(attrs["src"]) != "" {
				problems = append(problems, "external-"+tag)
			}
		case "a":
			href := strings.TrimSpace(attrs["href"])
			if href != "" && !strings.HasPrefix(href, "https://") && !strings.HasPrefix(href, "http://") && !strings.HasPrefix(href, "#") {
				problems = append(problems, "local-link")
			}
			if (strings.HasPrefix(href, "https://") || strings.HasPrefix(href, "http://")) && !classes["ref"] {
				problems = append(problems, "bare-link")
			}
		case "article":
			if classes["card-item"] {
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
			if curCard != nil && classes["tech-drawer"] {
				curCard.drawers++
			}
		case "li":
			if v := attrs["data-entry"]; v != "" {
				curEntID = v
			}
		case "pre":
			if classes["entry-text"] {
				inPre = true
				preBuf.Reset()
			}
		}
	}

	css := strings.ToLower(styleBuf.String())
	if strings.Contains(css, "@import") || strings.Contains(css, "url(") {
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
	if len(wantIDs) != len(gotIDs) {
		problems = append(problems, "coverage")
	} else {
		for idx := range wantIDs {
			if wantIDs[idx] != gotIDs[idx] {
				problems = append(problems, "coverage")
				break
			}
		}
		for _, f := range found {
			if want, ok := byID[f[0]]; !ok || f[1] != want {
				problems = append(problems, "entry-text")
				break
			}
		}
	}

	for _, marker := range []string{
		`id="search"`,
		`id="hide-infra"`,
		`id="toggle-tech"`,
		`id="empty"`,
		`id="checklist"`,
		`id="glossary"`,
		`data-filter="all"`,
		`data-filter="hot"`,
		`id="btn-theme"`,
		`id="btn-export-md"`,
		`id="btn-reset-qa"`,
		`id="qa-progress"`,
	} {
		if !strings.Contains(page, marker) {
			problems = append(problems, "missing-control:"+marker)
		}
	}
	footerWant := fmt.Sprintf("覆盖全部 %d 条原版更新", len(entries))
	if !strings.Contains(page, footerWant) {
		problems = append(problems, "footer")
	}

	if len(problems) > 0 {
		return errcode.New(ErrReleaseNotesInvalid, "release notes HTML audit failed: "+strings.Join(problems, ", "))
	}
	return nil
}

func findTagEnd(s string, start int) int {
	var quote byte
	for i := start; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

func parseStartTag(raw string) (string, map[string]string) {
	raw = strings.TrimSuffix(strings.TrimSpace(raw), "/")
	i := 0
	for i < len(raw) && !isSpaceByte(raw[i]) {
		i++
	}
	tag := strings.ToLower(raw[:i])
	attrs := make(map[string]string)
	for i < len(raw) {
		for i < len(raw) && isSpaceByte(raw[i]) {
			i++
		}
		if i >= len(raw) {
			break
		}
		kStart := i
		for i < len(raw) && !isSpaceByte(raw[i]) && raw[i] != '=' {
			i++
		}
		key := strings.ToLower(raw[kStart:i])
		for i < len(raw) && isSpaceByte(raw[i]) {
			i++
		}
		if i >= len(raw) || raw[i] != '=' {
			attrs[key] = ""
			continue
		}
		i++ // skip '='
		for i < len(raw) && isSpaceByte(raw[i]) {
			i++
		}
		if i >= len(raw) {
			attrs[key] = ""
			break
		}
		var val string
		if raw[i] == '"' || raw[i] == '\'' {
			q := raw[i]
			i++
			vStart := i
			for i < len(raw) && raw[i] != q {
				i++
			}
			val = html.UnescapeString(raw[vStart:i])
			if i < len(raw) {
				i++
			}
		} else {
			vStart := i
			for i < len(raw) && !isSpaceByte(raw[i]) {
				i++
			}
			val = html.UnescapeString(raw[vStart:i])
		}
		attrs[key] = val
	}
	return tag, attrs
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func classSet(classAttr string) map[string]bool {
	out := make(map[string]bool)
	for _, f := range strings.Fields(classAttr) {
		out[f] = true
	}
	return out
}

func indexFold(s, substr string) int {
	return strings.Index(strings.ToLower(s), strings.ToLower(substr))
}
