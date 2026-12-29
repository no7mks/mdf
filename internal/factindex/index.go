package factindex

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

// BlobReader reads raw file bytes for a normalized repo-relative POSIX path.
// Implementations MUST be safe for concurrent read-only calls from multiple goroutines.
type BlobReader func(path string) ([]byte, error)

// FSBlobReader returns a concurrency-safe read-only BlobReader rooted at repoRoot.
// It validates repoRoot symlink resolution once at init, verifies every entry exists as a
// regular file in tree and on disk (Lstat), and checks ancestor directory symlinks against
// realRoot with a strict path-separator boundary to prevent symlink escape.
func FSBlobReader(repoRoot string, tree gitprobe.TreeView) BlobReader {
	realRoot, rootErr := filepath.EvalSymlinks(repoRoot)
	if rootErr == nil {
		realRoot = filepath.Clean(realRoot)
	}
	rootPrefix := realRoot + string(os.PathSeparator)
	type fsDirEntry struct {
		realDir string
		err     error
	}
	var dirCache sync.Map
	if rootErr == nil {
		dirCache.Store(".", fsDirEntry{realDir: realRoot})
		dirCache.Store("", fsDirEntry{realDir: realRoot})
	}

	var resolveParentDir func(relDir string) (string, error)
	resolveParentDir = func(relDir string) (string, error) {
		if relDir == "" {
			relDir = "."
		}
		if v, ok := dirCache.Load(relDir); ok {
			e := v.(fsDirEntry)
			return e.realDir, e.err
		}
		parentReal, err := resolveParentDir(path.Dir(relDir))
		if err != nil {
			return "", err
		}
		cand := filepath.Join(parentReal, path.Base(relDir))
		info, err := os.Lstat(cand)
		if err != nil {
			dirCache.Store(relDir, fsDirEntry{err: err})
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			dirCache.Store(relDir, fsDirEntry{realDir: cand})
			return cand, nil
		}
		resolved, err := filepath.EvalSymlinks(cand)
		if err != nil {
			dirCache.Store(relDir, fsDirEntry{err: err})
			return "", err
		}
		resolved = filepath.Clean(resolved)
		if resolved != realRoot && !strings.HasPrefix(resolved, rootPrefix) {
			escErr := fmt.Errorf("directory %q escapes repository root via symlink", relDir)
			dirCache.Store(relDir, fsDirEntry{err: escErr})
			return "", escErr
		}
		dirCache.Store(relDir, fsDirEntry{realDir: resolved})
		return resolved, nil
	}

	return func(p string) ([]byte, error) {
		if rootErr != nil {
			return nil, fmt.Errorf("resolve repository root %q: %w", repoRoot, rootErr)
		}
		norm, err := config.NormalizeRepoPath(p)
		if err != nil || norm != p || norm == "." {
			return nil, fmt.Errorf("invalid repository path %q", p)
		}
		entry, ok := tree.Get(p)
		if !ok {
			return nil, os.ErrNotExist
		}
		if !IsRegularMode(entry.Mode) {
			return nil, fmt.Errorf("path %q is not a regular file (mode %s)", p, entry.Mode)
		}
		parentReal, err := resolveParentDir(path.Dir(p))
		if err != nil {
			return nil, err
		}
		fullPath := filepath.Join(parentReal, path.Base(p))
		info, err := os.Lstat(fullPath)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("path %q is not a regular file on disk", p)
		}
		return os.ReadFile(fullPath)
	}
}

// DeadLink describes a broken or invalid Markdown link discovered during indexing.
type DeadLink struct {
	DocPath string
	Line    int
	Dest    string
	Reason  string
}

// EmptyTrack describes an invalid or zero-match frontmatter tracks declaration.
type EmptyTrack struct {
	DocPath string
	Pattern string
	Reason  string
}

// Index is the deterministic three-layer code <-> documentation bidirectional index.
type Index struct {
	DirSet              map[string]struct{}
	Contracts           map[string]struct{}
	FactDocs            map[string]struct{}
	OrdinaryCheckDocs   map[string]struct{}
	SourceModule        map[string]string
	UnownedSources      []string
	ModuleFactDocs      map[string][]string
	OverviewDocs        map[string][]string
	UndocumentedModules []string
	DocModules          map[string][]string
	DocExactSources     map[string][]string
	SourceExactDocs     map[string][]string
	InboundDocs         map[string][]string
	OutboundFactDocs    map[string][]string
	ParsedDocs          map[string]ParsedMarkdown
	DeadLinks           []DeadLink
	EmptyTracks         []EmptyTrack
	OrphanFactDocs      []string

	cfg               config.RepoConfig
	tree              gitprobe.TreeView
	dirFiles          map[string][]string
	dirChildren       map[string][]string
	skipOutboundLinks map[string]struct{}
}

// ShallowCloneTreeOnly returns a fresh Index sharing immutable Pass-1 fields
// with fresh Pass-2/3 edge and diagnostic collections. When copyParsedDocs is true,
// already-parsed Markdown entries are copied into the clone's ParsedDocs map.
func (idx *Index) ShallowCloneTreeOnly(copyParsedDocs bool) *Index {
	if idx == nil {
		return nil
	}
	parsed := make(map[string]ParsedMarkdown, len(idx.ParsedDocs))
	if copyParsedDocs {
		for k, v := range idx.ParsedDocs {
			parsed[k] = v
		}
	}
	return &Index{
		DirSet:              idx.DirSet,
		Contracts:           idx.Contracts,
		FactDocs:            idx.FactDocs,
		OrdinaryCheckDocs:   idx.OrdinaryCheckDocs,
		SourceModule:        idx.SourceModule,
		UnownedSources:      idx.UnownedSources,
		ModuleFactDocs:      idx.ModuleFactDocs,
		OverviewDocs:        idx.OverviewDocs,
		UndocumentedModules: idx.UndocumentedModules,
		DocModules:          idx.DocModules,
		DocExactSources:     make(map[string][]string),
		SourceExactDocs:     make(map[string][]string),
		InboundDocs:         make(map[string][]string),
		OutboundFactDocs:    make(map[string][]string),
		ParsedDocs:          parsed,
		cfg:                 idx.cfg,
		tree:                idx.tree,
		dirFiles:            idx.dirFiles,
		dirChildren:         idx.dirChildren,
		skipOutboundLinks:   idx.skipOutboundLinks,
	}
}

// SkipsOutboundLinks reports whether p is an unmanaged third-party Agent Skill
// Markdown document whose outbound link diagnostics are excluded by default.
func (idx *Index) SkipsOutboundLinks(p string) bool {
	if idx == nil || len(idx.skipOutboundLinks) == 0 {
		return false
	}
	_, ok := idx.skipOutboundLinks[p]
	return ok
}

// IsRegularMode reports whether a Git tree entry mode is a regular file.
func IsRegularMode(mode string) bool {
	return mode == "100644" || mode == "100755"
}

// IsExcludedDirSegment reports whether any directory segment of p matches an excluded
// third-party or generated directory name (vendor, node_modules, dist, build, gen, generated).
// The filename segment itself is never treated as a directory segment.
func IsExcludedDirSegment(p string) bool {
	return scope.IsExcludedDirSegment(p)
}

// IsTestFile reports whether p is a test source file or lives under a test/tests/__tests__ directory segment.
func IsTestFile(p string) bool {
	return scope.IsTestFile(p)
}

// IsGeneratedFile reports whether p is a generated source file or lives under an excluded directory segment.
func IsGeneratedFile(p string) bool {
	return scope.IsGeneratedFile(p)
}

// IsGeneratedFileForConfig reports whether p is a generated source file or lives under a
// default-excluded directory segment under cfg.
func IsGeneratedFileForConfig(p string, cfg config.RepoConfig) bool {
	return scope.IsGeneratedFileForConfig(p, cfg)
}

type segTrieNode struct {
	children map[string]*segTrieNode
	value    string
	hasVal   bool
}

func newSegTrie() *segTrieNode {
	return &segTrieNode{}
}

func (t *segTrieNode) insert(p, val string) {
	if p == "" {
		return
	}
	if p == "." {
		t.value = val
		t.hasVal = true
		return
	}
	cur := t
	for len(p) > 0 {
		slash := strings.IndexByte(p, '/')
		var seg string
		if slash < 0 {
			seg = p
			p = ""
		} else {
			seg = p[:slash]
			p = p[slash+1:]
		}
		if cur.children == nil {
			cur.children = make(map[string]*segTrieNode, 4)
		}
		next, ok := cur.children[seg]
		if !ok {
			next = &segTrieNode{}
			cur.children[seg] = next
		}
		cur = next
	}
	cur.value = val
	cur.hasVal = true
}

func (t *segTrieNode) longestMatch(p string) (string, bool) {
	if t == nil {
		return "", false
	}
	cur := t
	matched := ""
	ok := false
	if cur.hasVal {
		matched = cur.value
		ok = true
	}
	rest := p
	for len(rest) > 0 {
		slash := strings.IndexByte(rest, '/')
		var seg string
		if slash < 0 {
			seg = rest
			rest = ""
		} else {
			seg = rest[:slash]
			rest = rest[slash+1:]
		}
		if cur.children == nil {
			break
		}
		next, exists := cur.children[seg]
		if !exists {
			break
		}
		cur = next
		if cur.hasVal {
			matched = cur.value
			ok = true
		}
	}
	return matched, ok
}

func (t *segTrieNode) matchesAny(p string) bool {
	_, ok := t.longestMatch(p)
	return ok
}

type prefixMatcher struct {
	trie *segTrieNode
}

func newPrefixMatcher(prefixes []string) prefixMatcher {
	if len(prefixes) == 0 {
		return prefixMatcher{}
	}
	tr := newSegTrie()
	for _, pref := range prefixes {
		tr.insert(pref, pref)
	}
	return prefixMatcher{trie: tr}
}

func (m prefixMatcher) match(p string) bool {
	return m.trie.matchesAny(p)
}

func isADR(p string) bool {
	return p == "docs/context/adr" || strings.HasPrefix(p, "docs/context/adr/")
}

// Build constructs the complete three-layer bidirectional index across all checked docs in tree.
func Build(cfg config.RepoConfig, tree gitprobe.TreeView, readBlob BlobReader) (*Index, error) {
	return BuildSubset(cfg, tree, readBlob, nil)
}

// BuildSubset constructs the index over tree, reading and parsing only the Markdown paths
// present in docFilter (or all checked Markdown docs when docFilter == nil).
func BuildSubset(cfg config.RepoConfig, tree gitprobe.TreeView, readBlob BlobReader, docFilter map[string]struct{}) (*Index, error) {
	idx := BuildTreeOnly(cfg, tree)
	if err := idx.PopulateDocs(readBlob, docFilter); err != nil {
		return nil, err
	}
	return idx, nil
}

// BuildTreeOnly executes Pass 1 (O(|Tree|) classification, DirSet, Module ownership, Layer 1 mapping)
// without reading any Markdown blobs from disk.
func BuildTreeOnly(cfg config.RepoConfig, tree gitprobe.TreeView) *Index {
	factRoots := cfg.FactRoots
	if len(factRoots) == 0 && !cfg.Present {
		factRoots = config.DefaultFactRoots
	}

	contractMatcher := newPrefixMatcher(cfg.Contracts)
	reviewRuleMatcher := newPrefixMatcher(cfg.ReviewRules)
	ignoredMatcher := newPrefixMatcher(cfg.DisposableIgnored)
	factRootMatcher := newPrefixMatcher(factRoots)
	sourceRootMatcher := newPrefixMatcher(cfg.SourceRoots)

	modTrie := newSegTrie()
	modNames := make([]string, 0, len(cfg.Modules))
	var explicitModDocs []string
	for name := range cfg.Modules {
		modNames = append(modNames, name)
	}
	sort.Strings(modNames)
	for _, name := range modNames {
		mc := cfg.Modules[name]
		for _, mp := range mc.EffectivePaths() {
			modTrie.insert(mp, name)
		}
		explicitModDocs = append(explicitModDocs, mc.Docs...)
	}
	explicitModDocMatcher := newPrefixMatcher(explicitModDocs)

	idx := &Index{
		DirSet:            make(map[string]struct{}, 256),
		Contracts:         make(map[string]struct{}),
		FactDocs:          make(map[string]struct{}),
		OrdinaryCheckDocs: make(map[string]struct{}),
		// Avoid repeated growth on the 10k workload without reserving an entire monorepo.
		SourceModule:     make(map[string]string, min(tree.Len(), 10_000)),
		ModuleFactDocs:   make(map[string][]string, len(cfg.Modules)),
		OverviewDocs:     make(map[string][]string, len(cfg.Modules)),
		DocModules:       make(map[string][]string),
		DocExactSources:  make(map[string][]string),
		SourceExactDocs:  make(map[string][]string),
		InboundDocs:      make(map[string][]string),
		OutboundFactDocs: make(map[string][]string),
		ParsedDocs:       make(map[string]ParsedMarkdown),
		cfg:              cfg,
		tree:             tree,
		dirFiles:         make(map[string][]string, 256),
		dirChildren:      make(map[string][]string, 256),
	}

	// Pass 1: Single-pass O(|Tree|) classification, DirSet/dirFiles/dirChildren, and Layer 1 bucketing.
	docsSystemBuckets := make(map[string][]string)
	var unowned []string

	tree.ForEachPrefix(".", func(p string, e gitprobe.TreeEntry) {
		// Record surviving ancestor directories with early break (amortized O(1)).
		slash := strings.LastIndexByte(p, '/')
		parentDir := ""
		if slash >= 0 {
			parentDir = p[:slash]
			cur := parentDir
			for cur != "" {
				if _, seen := idx.DirSet[cur]; seen {
					break
				}
				idx.DirSet[cur] = struct{}{}
				pSlash := strings.LastIndexByte(cur, '/')
				up := ""
				if pSlash >= 0 {
					up = cur[:pSlash]
				}
				idx.dirChildren[up] = append(idx.dirChildren[up], cur)
				cur = up
			}
		}

		if !IsRegularMode(e.Mode) {
			return
		}
		idx.dirFiles[parentDir] = append(idx.dirFiles[parentDir], p)

		// Explicit contract precedence (highest priority).
		isContract := contractMatcher.match(p)
		if isContract {
			idx.Contracts[p] = struct{}{}
		}

		// Markdown classification: FactDocs vs OrdinaryCheckDocs (preserved to retain valid
		// navigation edges and independent tracks checks). Unmanaged third-party Agent Skill
		// Markdown only skips outbound link diagnostics.
		if strings.HasSuffix(p, ".md") {
			isReviewRule := reviewRuleMatcher.match(p)
			isExplicitDoc := explicitModDocMatcher.match(p)
			defaultExcluded := isADR(p) || ignoredMatcher.match(p) || scope.IsExcludedDirForConfig(p, cfg)
			inFactDocs := isExplicitDoc || (factRootMatcher.match(p) && (isContract || isReviewRule || !defaultExcluded))
			inOrdDocs := !inFactDocs && (isContract || isReviewRule || !defaultExcluded)
			if inFactDocs {
				idx.FactDocs[p] = struct{}{}
				if strings.HasPrefix(p, "docs/system/") {
					rest := p[len("docs/system/"):]
					if sl := strings.IndexByte(rest, '/'); sl > 0 {
						seg := rest[:sl]
						docsSystemBuckets[seg] = append(docsSystemBuckets[seg], p)
					} else if strings.HasSuffix(rest, ".md") {
						seg := strings.TrimSuffix(rest, ".md")
						docsSystemBuckets[seg] = append(docsSystemBuckets[seg], p)
					}
				}
			} else if inOrdDocs {
				idx.OrdinaryCheckDocs[p] = struct{}{}
			}
			if (inFactDocs || inOrdDocs) && scope.IsThirdPartyAgentSkillPath(p) {
				matchedRoot, ok := factRootMatcher.trie.longestMatch(p)
				explicitFactRoot := ok && matchedRoot != "."
				if !isExplicitDoc && !isContract && !isReviewRule && !explicitFactRoot {
					if idx.skipOutboundLinks == nil {
						idx.skipOutboundLinks = make(map[string]struct{})
					}
					idx.skipOutboundLinks[p] = struct{}{}
				}
			}
			return
		}

		// Behavioral source ownership (longest exact segment prefix).
		if isContract {
			if modName, ok := modTrie.longestMatch(p); ok {
				idx.SourceModule[p] = modName
			}
			return
		}
		if scope.IsHardIsolated(p, true) || ignoredMatcher.match(p) || scope.IsTestFile(p) || scope.IsGeneratedFileForConfig(p, cfg) {
			return
		}
		if modName, ok := modTrie.longestMatch(p); ok {
			idx.SourceModule[p] = modName
		} else if sourceRootMatcher.match(p) {
			unowned = append(unowned, p)
		}
	})
	sort.Strings(unowned)
	idx.UnownedSources = unowned

	// Layer 1: Exact-segment module <-> FactDocs mapping.
	allFactDocs := sortedKeys(idx.FactDocs)
	for _, modName := range modNames {
		mc := cfg.Modules[modName]
		if mc.DocsNone {
			continue
		}
		var docs []string
		ov := make(map[string]struct{})
		if len(mc.Docs) > 0 {
			dm := newPrefixMatcher(mc.Docs)
			for _, d := range allFactDocs {
				if dm.match(d) {
					docs = append(docs, d)
				}
			}
			// Overview for explicit docs: mc.Docs[0] exact file or overview/index/README inside mc.Docs[0].
			first := mc.Docs[0]
			for _, d := range docs {
				if d == first || isOverviewFilename(d, first) {
					ov[d] = struct{}{}
				}
			}
		} else {
			bucket := docsSystemBuckets[modName]
			sort.Strings(bucket)
			exactFile := "docs/system/" + modName + ".md"
			dirPrefix := "docs/system/" + modName + "/"
			for _, d := range bucket {
				if d == exactFile || strings.HasPrefix(d, dirPrefix) {
					docs = append(docs, d)
					if d == exactFile || isOverviewFilename(d, "docs/system/"+modName) {
						ov[d] = struct{}{}
					}
				}
			}
		}
		idx.ModuleFactDocs[modName] = docs
		for _, d := range docs {
			idx.DocModules[d] = append(idx.DocModules[d], modName)
		}
		if len(ov) > 0 {
			idx.OverviewDocs[modName] = sortedKeys(ov)
		}
		if len(docs) == 0 {
			idx.UndocumentedModules = append(idx.UndocumentedModules, modName)
		}
	}
	return idx
}

// PopulateDocs runs Pass 2 & Pass 3 (bounded concurrent Markdown parsing, Layer 2/3 edges,
// dead links, empty tracks, and orphan FactDoc detection) for docs matching docFilter
// (or all checked Markdown docs when docFilter == nil).
func (idx *Index) PopulateDocs(readBlob BlobReader, docFilter map[string]struct{}) error {
	cfg := idx.cfg
	tree := idx.tree
	overviewSet := make(map[string]map[string]struct{}, len(idx.OverviewDocs))
	for m, ovs := range idx.OverviewDocs {
		s := make(map[string]struct{}, len(ovs))
		for _, d := range ovs {
			s[d] = struct{}{}
		}
		overviewSet[m] = s
	}

	// Pass 2: Bounded concurrent Markdown parsing.
	var toParse []string
	if docFilter == nil {
		toParse = make([]string, 0, len(idx.FactDocs)+len(idx.OrdinaryCheckDocs))
		for d := range idx.FactDocs {
			toParse = append(toParse, d)
		}
		for d := range idx.OrdinaryCheckDocs {
			toParse = append(toParse, d)
		}
	} else {
		toParse = make([]string, 0, len(docFilter))
		for d := range docFilter {
			if _, ok := idx.FactDocs[d]; ok {
				toParse = append(toParse, d)
			} else if _, ok := idx.OrdinaryCheckDocs[d]; ok {
				toParse = append(toParse, d)
			}
		}
	}
	sort.Strings(toParse)

	if len(toParse) > 0 {
		if readBlob == nil {
			return errcode.New(errcode.ErrInternal, "factindex: nil BlobReader")
		}
		needRead := make([]string, 0, len(toParse))
		for _, docPath := range toParse {
			if _, ok := idx.ParsedDocs[docPath]; !ok {
				needRead = append(needRead, docPath)
			}
		}
		if len(needRead) > 0 {
			parsedList := make([]ParsedMarkdown, len(needRead))
			errs := make([]error, len(needRead))

			workers := boundedWorkers(len(needRead))

			jobs := make(chan int, len(needRead))
			for i := range needRead {
				jobs <- i
			}
			close(jobs)

			var wg sync.WaitGroup
			wg.Add(workers)
			for w := 0; w < workers; w++ {
				go func() {
					defer wg.Done()
					for i := range jobs {
						data, err := readBlob(needRead[i])
						if err != nil {
							errs[i] = err
							continue
						}
						parsedList[i] = ParseMarkdown(needRead[i], data)
					}
				}()
			}
			wg.Wait()

			for i, err := range errs {
				if err != nil {
					return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read markdown %q", needRead[i]), err)
				}
				idx.ParsedDocs[needRead[i]] = parsedList[i]
			}
		}
	}

	// Pass 3: Layer 2 (explicit path links) & Layer 3 (frontmatter tracks) edge assembly.
	docExactSets := make(map[string]map[string]struct{})
	inboundSets := make(map[string]map[string]struct{})
	outboundSets := make(map[string]map[string]struct{})
	lazyAnchorCache := make(map[string]map[string]struct{})

	addExactEdge := func(doc, src string) {
		if docExactSets[doc] == nil {
			docExactSets[doc] = make(map[string]struct{})
		}
		if _, dup := docExactSets[doc][src]; dup {
			return
		}
		docExactSets[doc][src] = struct{}{}
		idx.SourceExactDocs[src] = append(idx.SourceExactDocs[src], doc)
	}

	lookupAnchors := func(targetDoc string) (map[string]struct{}, bool) {
		if pm, ok := idx.ParsedDocs[targetDoc]; ok {
			return pm.Anchors, true
		}
		if cached, ok := lazyAnchorCache[targetDoc]; ok {
			return cached, true
		}
		if readBlob == nil {
			return nil, false
		}
		data, err := readBlob(targetDoc)
		if err != nil {
			return nil, false
		}
		pm := ParseMarkdown(targetDoc, data)
		lazyAnchorCache[targetDoc] = pm.Anchors
		return pm.Anchors, true
	}

	isTrackedCodeOrContract := func(p string) bool {
		if _, ok := idx.Contracts[p]; ok {
			return true
		}
		_, ok := idx.SourceModule[p]
		return ok
	}

	for _, docPath := range toParse {
		pm := idx.ParsedDocs[docPath]
		_, isFactDoc := idx.FactDocs[docPath]
		skipDeadLinks := idx.SkipsOutboundLinks(docPath)

		// Layer 2: links & anchors.
		for _, link := range pm.Links {
			if link.IsExternal {
				continue
			}
			if link.InvalidReason != "" {
				if !skipDeadLinks {
					idx.DeadLinks = append(idx.DeadLinks, DeadLink{
						DocPath: docPath,
						Line:    link.Line,
						Dest:    link.RawDest,
						Reason:  link.InvalidReason,
					})
				}
				continue
			}
			if link.IsLocalOnly {
				if !skipDeadLinks && link.Anchor != "" {
					if _, ok := pm.Anchors[link.Anchor]; !ok {
						idx.DeadLinks = append(idx.DeadLinks, DeadLink{
							DocPath: docPath,
							Line:    link.Line,
							Dest:    link.RawDest,
							Reason:  fmt.Sprintf("heading anchor #%s not found in %s", link.Anchor, docPath),
						})
					}
				}
				continue
			}
			target := link.TargetPath
			if target == "" {
				continue
			}
			_, fileExists := tree.Get(target)
			_, dirExists := idx.DirSet[target]
			if target == "." && tree.Len() > 0 {
				dirExists = true
			}
			if !fileExists && !dirExists {
				if !skipDeadLinks {
					idx.DeadLinks = append(idx.DeadLinks, DeadLink{
						DocPath: docPath,
						Line:    link.Line,
						Dest:    link.RawDest,
						Reason:  fmt.Sprintf("target %q does not exist", target),
					})
				}
				continue
			}
			if dirExists && !fileExists {
				// Directory links validate existence only; never broadcast Layer 2 edges to children.
				if !skipDeadLinks && link.Anchor != "" {
					idx.DeadLinks = append(idx.DeadLinks, DeadLink{
						DocPath: docPath,
						Line:    link.Line,
						Dest:    link.RawDest,
						Reason:  fmt.Sprintf("anchor #%s is invalid on directory %q", link.Anchor, target),
					})
				}
				continue
			}
			// Target is an existing file.
			if !skipDeadLinks && link.Anchor != "" && strings.HasSuffix(target, ".md") {
				if anchors, ok := lookupAnchors(target); ok {
					if _, found := anchors[link.Anchor]; !found {
						idx.DeadLinks = append(idx.DeadLinks, DeadLink{
							DocPath: docPath,
							Line:    link.Line,
							Dest:    link.RawDest,
							Reason:  fmt.Sprintf("heading anchor #%s not found in %s", link.Anchor, target),
						})
					}
				}
			}
			if isFactDoc {
				if isTrackedCodeOrContract(target) {
					addExactEdge(docPath, target)
				}
				if _, targetIsFact := idx.FactDocs[target]; targetIsFact && target != docPath {
					if inboundSets[target] == nil {
						inboundSets[target] = make(map[string]struct{})
					}
					inboundSets[target][docPath] = struct{}{}
					if outboundSets[docPath] == nil {
						outboundSets[docPath] = make(map[string]struct{})
					}
					outboundSets[docPath][target] = struct{}{}
				}
			}
		}

		// Layer 3: optional frontmatter tracks.
		if pm.FrontmatterErr != "" {
			idx.EmptyTracks = append(idx.EmptyTracks, EmptyTrack{
				DocPath: docPath,
				Reason:  pm.FrontmatterErr,
			})
			continue
		}
		if pm.HasTracks {
			if len(pm.Tracks) == 0 {
				idx.EmptyTracks = append(idx.EmptyTracks, EmptyTrack{
					DocPath: docPath,
					Reason:  "frontmatter tracks list is empty",
				})
			}
			for _, pat := range pm.Tracks {
				matched, matchErr := idx.MatchTracksPattern(pat)
				if matchErr != nil {
					idx.EmptyTracks = append(idx.EmptyTracks, EmptyTrack{
						DocPath: docPath,
						Pattern: pat,
						Reason:  matchErr.Error(),
					})
					continue
				}
				if len(matched) == 0 {
					idx.EmptyTracks = append(idx.EmptyTracks, EmptyTrack{
						DocPath: docPath,
						Pattern: pat,
						Reason:  fmt.Sprintf("tracks pattern %q matches 0 regular files", pat),
					})
					continue
				}
				if isFactDoc {
					for _, m := range matched {
						if isTrackedCodeOrContract(m) {
							addExactEdge(docPath, m)
						}
					}
				}
			}
		}
	}

	for d, set := range docExactSets {
		idx.DocExactSources[d] = sortedKeys(set)
	}
	// Note: toParse is sorted ascending, so idx.SourceExactDocs[src] is already deterministically sorted!
	for d, set := range inboundSets {
		idx.InboundDocs[d] = sortedKeys(set)
	}
	for d, set := range outboundSets {
		idx.OutboundFactDocs[d] = sortedKeys(set)
	}

	// Orphan FactDoc detection (FactDocs ONLY, never OrdinaryCheckDocs, only when modules are declared).
	if len(cfg.Modules) > 0 {
		case2Candidates := make(map[string]struct{})
		for _, docPath := range toParse {
			if _, ok := idx.FactDocs[docPath]; !ok {
				continue
			}
			mods := idx.DocModules[docPath]
			hasExact := len(idx.DocExactSources[docPath]) > 0
			if len(mods) == 0 {
				if !hasExact && len(idx.OutboundFactDocs[docPath]) == 0 {
					idx.OrphanFactDocs = append(idx.OrphanFactDocs, docPath)
				}
				continue
			}
			// Case 2: multi-page module with overview doc -> non-overview leaf with inbound==0 and no L2/L3 code links.
			isOverview := false
			inMultiPageWithOverview := false
			for _, m := range mods {
				if len(idx.ModuleFactDocs[m]) > 1 && len(idx.OverviewDocs[m]) > 0 {
					inMultiPageWithOverview = true
					if _, ok := overviewSet[m][docPath]; ok {
						isOverview = true
					}
				}
			}
			if inMultiPageWithOverview && !isOverview && !hasExact && len(idx.InboundDocs[docPath]) == 0 {
				case2Candidates[docPath] = struct{}{}
			}
		}

		// When running in subset mode (docFilter != nil), lazily scan unparsed FactDocs ONCE
		// across all Case-2 candidates so cross-module and root-navigation inbound links protect
		// leaf docs without per-candidate scans or leaking unrelated historical debt.
		if docFilter != nil && len(case2Candidates) > 0 {
			var unparsedFactDocs []string
			for d := range idx.FactDocs {
				if _, parsed := idx.ParsedDocs[d]; !parsed {
					unparsedFactDocs = append(unparsedFactDocs, d)
				}
			}
			if len(unparsedFactDocs) > 0 {
				sort.Strings(unparsedFactDocs)
				hitsPerDoc := make([][]string, len(unparsedFactDocs))
				errs := make([]error, len(unparsedFactDocs))
				workers := boundedWorkers(len(unparsedFactDocs))
				jobs := make(chan int, len(unparsedFactDocs))
				for i := range unparsedFactDocs {
					jobs <- i
				}
				close(jobs)

				var wg sync.WaitGroup
				wg.Add(workers)
				for w := 0; w < workers; w++ {
					go func() {
						defer wg.Done()
						for i := range jobs {
							otherDoc := unparsedFactDocs[i]
							data, err := readBlob(otherDoc)
							if err != nil {
								errs[i] = err
								continue
							}
							pm := ParseMarkdown(otherDoc, data)
							var hits []string
							for _, link := range pm.Links {
								if link.IsExternal || link.IsLocalOnly || link.InvalidReason != "" {
									continue
								}
								target := link.TargetPath
								if target == "" || target == otherDoc {
									continue
								}
								if _, isCand := case2Candidates[target]; isCand {
									hits = append(hits, target)
								}
							}
							hitsPerDoc[i] = hits
						}
					}()
				}
				wg.Wait()

				for i, err := range errs {
					if err != nil {
						return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read markdown %q", unparsedFactDocs[i]), err)
					}
					otherDoc := unparsedFactDocs[i]
					for _, target := range hitsPerDoc[i] {
						if inboundSets[target] == nil {
							inboundSets[target] = make(map[string]struct{})
						}
						inboundSets[target][otherDoc] = struct{}{}
					}
				}
				for cand := range case2Candidates {
					if len(inboundSets[cand]) > 0 {
						idx.InboundDocs[cand] = sortedKeys(inboundSets[cand])
						delete(case2Candidates, cand)
					}
				}
			}
		}

		for cand := range case2Candidates {
			idx.OrphanFactDocs = append(idx.OrphanFactDocs, cand)
		}
	}
	sort.Strings(idx.OrphanFactDocs)

	return nil
}

func boundedWorkers(n int) int {
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}
	if workers > n {
		workers = n
	}
	return workers
}

// ResolveSourceTargets returns the target FactDocs for a behavioral source or contract path.
// Exact Layer 2/3 hits take precedence; otherwise falls back to Layer 1 module ownership,
// prioritizing OverviewDocs and contract-linked docs for multi-page modules.
func (idx *Index) ResolveSourceTargets(srcPath string) []string {
	if exact := idx.SourceExactDocs[srcPath]; len(exact) > 0 {
		return append([]string(nil), exact...)
	}
	modName, ok := idx.SourceModule[srcPath]
	if !ok {
		return nil
	}
	docs := idx.ModuleFactDocs[modName]
	if len(docs) <= 1 {
		return append([]string(nil), docs...)
	}
	prioritized := make(map[string]struct{}, len(idx.OverviewDocs[modName])+2)
	for _, d := range idx.OverviewDocs[modName] {
		prioritized[d] = struct{}{}
	}
	for _, d := range docs {
		for _, s := range idx.DocExactSources[d] {
			if _, isContract := idx.Contracts[s]; isContract {
				prioritized[d] = struct{}{}
				break
			}
		}
	}
	if len(prioritized) > 0 {
		return sortedKeys(prioritized)
	}
	return append([]string(nil), docs...)
}

// MatchTracksPattern returns all regular files in idx.tree matching a segment-safe tracks glob pattern.
func (idx *Index) MatchTracksPattern(rawPattern string) ([]string, error) {
	patSegs, litDir, hasWild, err := parseTracksPattern(rawPattern)
	if err != nil {
		return nil, err
	}
	if !hasWild {
		norm := strings.Join(patSegs, "/")
		if e, ok := idx.tree.Get(norm); ok && IsRegularMode(e.Mode) {
			return []string{norm}, nil
		}
		return nil, nil
	}

	// Fast path: <litDir>/** matches every regular file under litDir without per-file segment splitting.
	matchAllUnderDir := len(patSegs) >= 2 && patSegs[len(patSegs)-1] == "**" && litDir != "" &&
		strings.Count(litDir, "/")+2 == len(patSegs)

	var matched []string
	var walk func(dir string)
	walk = func(dir string) {
		if matchAllUnderDir {
			matched = append(matched, idx.dirFiles[dir]...)
		} else {
			for _, f := range idx.dirFiles[dir] {
				if matchSegments(patSegs, f) {
					matched = append(matched, f)
				}
			}
		}
		for _, child := range idx.dirChildren[dir] {
			walk(child)
		}
	}

	if litDir == "" {
		walk("")
	} else {
		// Only walk litDir subtree if litDir exists as a directory in the tree.
		if _, exists := idx.DirSet[litDir]; exists {
			walk(litDir)
		}
	}
	return matched, nil
}

// MatchSegmentGlob checks whether repo-relative path p matches segment-safe glob pattern.
func MatchSegmentGlob(rawPattern, p string) (bool, error) {
	patSegs, _, hasWild, err := parseTracksPattern(rawPattern)
	if err != nil {
		return false, err
	}
	if !hasWild {
		return p == strings.Join(patSegs, "/"), nil
	}
	return matchSegments(patSegs, p), nil
}

// MatchAnyPath parses rawPattern once and reports whether any path in paths matches it.
func MatchAnyPath(rawPattern string, paths []string) (bool, error) {
	patSegs, _, hasWild, err := parseTracksPattern(rawPattern)
	if err != nil {
		return false, err
	}
	if !hasWild {
		exact := strings.Join(patSegs, "/")
		for _, p := range paths {
			if p == exact {
				return true, nil
			}
		}
		return false, nil
	}
	for _, p := range paths {
		if matchSegments(patSegs, p) {
			return true, nil
		}
	}
	return false, nil
}

func parseTracksPattern(raw string) (segs []string, litDir string, hasWild bool, err error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, "", false, fmt.Errorf("invalid tracks pattern %q", raw)
	}
	if strings.ContainsRune(raw, '\\') || strings.ContainsRune(raw, '\x00') {
		return nil, "", false, fmt.Errorf("tracks pattern %q must use POSIX '/' separators", raw)
	}
	if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && raw[1] == ':' && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z'))) {
		return nil, "", false, fmt.Errorf("tracks pattern %q must be repo-relative", raw)
	}
	parts := strings.Split(strings.TrimSuffix(raw, "/"), "/")
	var clean []string
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return nil, "", false, fmt.Errorf("tracks pattern %q escapes repository root", raw)
		}
		clean = append(clean, seg)
	}
	if len(clean) == 0 {
		return nil, "", false, fmt.Errorf("empty tracks pattern %q", raw)
	}
	litCount := 0
	for i, seg := range clean {
		if strings.ContainsAny(seg, "*?[") {
			hasWild = true
			if seg != "**" && strings.Contains(seg, "**") {
				return nil, "", false, fmt.Errorf("invalid glob segment %q in %q", seg, raw)
			}
			// Validate single-segment glob syntax using path.Match.
			if seg != "**" {
				if _, mErr := path.Match(seg, ""); mErr != nil {
					return nil, "", false, fmt.Errorf("invalid glob pattern %q: %w", raw, mErr)
				}
			}
		} else if !hasWild && i < len(clean)-1 {
			litCount++
		}
	}
	if hasWild && litCount > 0 {
		litDir = strings.Join(clean[:litCount], "/")
	}
	return clean, litDir, hasWild, nil
}

func matchSegments(patSegs []string, filePath string) bool {
	pathSegs := strings.Split(filePath, "/")
	return matchSegSlice(patSegs, pathSegs)
}

func matchSegSlice(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Skip consecutive **
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegSlice(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if strings.ContainsAny(pat[0], "*?[") {
			ok, err := path.Match(pat[0], segs[0])
			if err != nil || !ok {
				return false
			}
		} else if pat[0] != segs[0] {
			return false
		}
		pat = pat[1:]
		segs = segs[1:]
	}
	return len(segs) == 0
}

func isOverviewFilename(docPath, dirPrefix string) bool {
	if dirPrefix == "." {
		return docPath == "overview.md" || docPath == "index.md" || docPath == "README.md"
	}
	p := dirPrefix + "/"
	return docPath == p+"overview.md" || docPath == p+"index.md" || docPath == p+"README.md"
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
