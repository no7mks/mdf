package importv3

import (
	"fmt"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
)

type hookSlotSpec struct {
	slot    string
	aliases []string
	dst     *string
}

func parseImportV3Hooks(manifest *config.YAMLNode, tree gitprobe.TreeView, cfg *config.RepoConfig, a *v3Analysis) error {
	hooksNode := manifest.Get("hooks")
	if hooksNode == nil {
		return nil
	}
	if hooksNode.Kind() != config.YAMLMap {
		a.UnmappedItems = append(a.UnmappedItems, "manifest.hooks: expected YAML mapping")
		return nil
	}

	slots := []hookSlotSpec{
		{slot: "post_start", aliases: []string{"post-start", "post-gitflow-start"}, dst: &cfg.Hooks.PostStart},
		{slot: "pre_finish", aliases: []string{"pre-finish", "pre-gitflow-finish"}, dst: &cfg.Hooks.PreFinish},
	}
	known := make(map[string]struct{}, 4)
	for _, s := range slots {
		for _, alias := range s.aliases {
			known[alias] = struct{}{}
		}
	}

	keys := append([]string(nil), hooksNode.Keys()...)
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := known[k]; !ok {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("manifest.hooks.%s: unsupported hook name", k))
		}
	}

	for _, s := range slots {
		var present []string
		for _, alias := range s.aliases {
			if hooksNode.Get(alias) != nil {
				present = append(present, alias)
			}
		}
		if len(present) == 0 {
			continue
		}
		if len(present) > 1 {
			sort.Strings(present)
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("manifest.hooks: conflicting aliases (%s) for hooks.%s", strings.Join(present, ", "), s.slot))
			continue
		}
		alias := present[0]
		entry := hooksNode.Get(alias)
		if entry.Kind() != config.YAMLMap {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("manifest.hooks.%s: unsupported non-mapping hook entry", alias))
			continue
		}
		hookType := strings.TrimSpace(entry.Get("type").Str())
		if hookType != "rule" {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("manifest.hooks.%s: unsupported hook type %q (only type: rule is migrated)", alias, hookType))
			continue
		}
		if cmd := entry.Get("command"); cmd != nil && (cmd.Kind() != config.YAMLScalar || strings.TrimSpace(cmd.Str()) != "") {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("manifest.hooks.%s: command field is not auto-executed in v4", alias))
			continue
		}
		rawPath := strings.TrimSpace(entry.Get("path").Str())
		if rawPath == "" {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("manifest.hooks.%s: missing rule path", alias))
			continue
		}
		norm, err := config.NormalizeRepoPath(rawPath)
		if err != nil {
			return err
		}
		if norm == "." {
			return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("manifest.hooks.%s path must be a file path, not '.'", alias))
		}
		e, ok := tree.Get(norm)
		if !ok || !factindex.IsRegularMode(e.Mode) {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("manifest.hooks.%s: missing or non-regular rule path %s", alias, norm))
			continue
		}
		*s.dst = norm
	}
	return nil
}
