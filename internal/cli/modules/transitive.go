package modules

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/pbufio/pbuf-registry/gen/pbuf-registry/v1"
	"github.com/pbufio/pbuf-registry/internal/cli/bsr"
	"github.com/pbufio/pbuf-registry/internal/cli/model"
	"github.com/pbufio/pbuf-registry/internal/cli/patcher"
	"github.com/pbufio/pbuf-registry/internal/cli/registry"
	"github.com/yoheimuta/go-protoparser/v4"
	"github.com/yoheimuta/go-protoparser/v4/parser"
	"golang.org/x/mod/semver"
)

// protoImports returns import paths declared in a .proto file. It uses the same
// parser as the registry server, so registry files are known to parse.
func protoImports(filename, content string) ([]string, error) {
	parsed, err := protoparser.Parse(strings.NewReader(content), protoparser.WithFilename(filename))
	if err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", filename, err)
	}

	var imports []string
	for _, el := range parsed.ProtoBody {
		if imp, ok := el.(*parser.Import); ok {
			// The parser preserves the quotes and escapes in the source literal.
			if len(imp.Location) < 2 {
				return nil, fmt.Errorf("invalid import in %s", filename)
			}
			name := imp.Location[1 : len(imp.Location)-1]
			if strings.Contains(name, `\`) {
				name, err = strconv.Unquote(`"` + name + `"`)
				if err != nil {
					return nil, fmt.Errorf("cannot decode import %s in %s: %w", imp.Location, filename, err)
				}
			}
			imports = append(imports, path.Clean(name))
		}
	}
	return imports, nil
}

// dedicatedOutputRoots excludes directories that can contain project sources.
// Only dedicated outputs can safely be skipped during the workspace scan.
func dedicatedOutputRoots(config *model.Config) map[string]bool {
	roots := make(map[string]bool)
	for _, m := range config.Modules {
		out, err := patcher.NormalizeRelativeDir(m.OutputFolder)
		if err == nil && out == "" && bsr.IsBSRModule(m) {
			out = bsr.DefaultOutputFolder
		}
		if err == nil && out != "" {
			roots[out] = true
		}
		if genOut, err := patcher.NormalizeRelativeDir(m.GenerateOutputFolder); err == nil && genOut != "" {
			roots[genOut] = true
		}
	}
	delete(roots, ".")
	for _, dir := range config.Export.Paths {
		export, err := patcher.NormalizeRelativeDir(dir)
		if err != nil {
			continue
		}
		if export == "" || export == "." {
			return nil // The entire workspace is exported.
		}
		sep := string(filepath.Separator)
		for root := range roots {
			if strings.HasPrefix(root+sep, export+sep) || strings.HasPrefix(export+sep, root+sep) {
				delete(roots, root)
			}
		}
	}
	return roots
}

// ownProtoFiles lists the project's own .proto files: every .proto file in the workspace
// outside hidden directories, node_modules and skipDirs.
func ownProtoFiles(skipDirs map[string]bool) ([]string, error) {
	var files []string
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("cannot scan %s during import resolution: %w", path, err)
		}
		if d.IsDir() {
			if path != "." && (skipDirs[path] || strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && strings.HasSuffix(path, ".proto") {
			files = append(files, path)
		}
		return nil
	})
	return files, err
}

// dedupeByName keeps one candidate per module name, preferring the higher semver tag.
func dedupeByName(candidates []*model.Module) []*model.Module {
	var result []*model.Module
	idx := make(map[string]int)
	for _, m := range candidates {
		i, ok := idx[m.Name]
		if !ok {
			idx[m.Name] = len(result)
			result = append(result, m)
			continue
		}
		oldVer, newVer := normalizeSemver(result[i].Tag), normalizeSemver(m.Tag)
		if semver.IsValid(newVer) && (!semver.IsValid(oldVer) || semver.Compare(newVer, oldVer) > 0) {
			result[i] = m
		}
	}
	return result
}

// Match the most specific output directory at a path component boundary.
func containingRoot(file string, roots []string) string {
	var match string
	for _, root := range roots {
		if len(root) > len(match) && strings.HasPrefix(file, root+string(filepath.Separator)) {
			match = root
		}
	}
	return match
}

// Direct files seed their own output unless the import names another output.
// Unqualified project imports are shared by all roots under the empty key.
func importSeeds(written []string, skipDirs map[string]bool, roots []string) (map[string][]string, map[string]bool, error) {
	ownFiles, err := ownProtoFiles(skipDirs)
	if err != nil {
		return nil, nil, err
	}
	present := make(map[string]bool)
	seeds := make(map[string][]string)
	for _, file := range slices.Concat(written, ownFiles) {
		if present[file] {
			continue
		}
		content, err := os.ReadFile(file)
		if err != nil {
			return nil, nil, err
		}
		present[file] = true
		imports, err := protoImports(file, string(content))
		if err != nil {
			return nil, nil, err
		}
		owner := containingRoot(file, roots)
		for _, imp := range imports {
			root := containingRoot(filepath.FromSlash(imp), roots)
			if root == "" {
				root = owner
			}
			seeds[root] = append(seeds[root], imp)
		}
	}
	return seeds, present, nil
}

func vendorWholeModules(modules []*model.Module, client v1.RegistryClient, patchers []patcher.Patcher) error {
	for _, m := range modules {
		log.Printf("vendoring transitive dependency: %s@%s", m.Name, m.Tag)
		if _, err := registry.VendorRegistryModule(m, client, patchers); err != nil {
			return fmt.Errorf("failed to vendor transitive dependency %s: %w", m.Name, err)
		}
	}
	return nil
}

func vendorTransitiveFiles(
	config *model.Config,
	candidates []*model.Module,
	written []string,
	client v1.RegistryClient,
	patchers []patcher.Patcher,
	allTransitive bool,
) error {
	if allTransitive || len(candidates) == 0 {
		return vendorWholeModules(candidates, client, patchers)
	}

	// In shared directories a previous download is indistinguishable from a
	// project source. Preserve whole-module updates there, independently per root.
	dedicated := dedicatedOutputRoots(config)
	var shared []*model.Module
	byRoot := make(map[string][]*model.Module)
	var roots []string
	for _, m := range candidates {
		root, err := patcher.NormalizeRelativeDir(m.OutputFolder)
		if err != nil {
			return err
		}
		if !dedicated[root] {
			shared = append(shared, m)
			continue
		}
		if _, ok := byRoot[root]; !ok {
			roots = append(roots, root)
		}
		byRoot[root] = append(byRoot[root], m)
	}
	if len(roots) == 0 {
		return vendorWholeModules(shared, client, patchers)
	}

	seeds, present, err := importSeeds(written, dedicated, roots)
	if err != nil {
		log.Printf("warning: %v; vendoring transitive dependencies as whole modules", err)
		return vendorWholeModules(candidates, client, patchers)
	}
	for _, root := range roots {
		imports := slices.Concat(seeds[root], seeds[""])
		if err := vendorImportedFilesInRoot(root, dedupeByName(byRoot[root]), imports, present, client, patchers); err != nil {
			return err
		}
	}
	return vendorWholeModules(shared, client, patchers)
}

type providedFile struct {
	module   *model.Module
	filename string
	content  string
}

type plannedFile struct {
	file   *providedFile
	target string
}

func vendorImportedFilesInRoot(
	root string,
	candidates []*model.Module,
	seeds []string,
	present map[string]bool,
	client v1.RegistryClient,
	patchers []patcher.Patcher,
) error {
	q := importQueue{root: root, present: present, seen: make(map[string]bool)}
	q.add(seeds)
	if len(q.pending) == 0 {
		return nil
	}
	var files []*providedFile
	for _, m := range candidates {
		protos, err := registry.PullModuleFiles(m, client)
		if err != nil {
			return fmt.Errorf("failed to pull transitive dependency %s@%s: %w", m.Name, m.Tag, err)
		}
		for _, f := range protos {
			name, ok := patcher.MapVendoredProtoPath(f.Filename, "", "")
			if ok {
				files = append(files, &providedFile{module: m, filename: filepath.ToSlash(name), content: f.Content})
			}
		}
	}

	// Resolve the entire graph before writing. Fallback must use only the
	// original registry paths, even when a suffix match was visited earlier.
	plan, err := q.resolve(files)
	if err != nil {
		log.Printf("warning: %v; vendoring transitive dependencies in %q as whole modules", err, root)
		plan = make([]plannedFile, 0, len(files))
		for _, f := range files {
			plan = append(plan, plannedFile{f, filepath.Join(root, f.filename)})
		}
	}

	used := make(map[*model.Module]bool)
	for _, item := range plan {
		f := item.file
		if err := patcher.WriteVendoredProto(item.target, root, f.module.GenerateOutputFolder, f.content, patchers); err != nil {
			return fmt.Errorf("failed to vendor transitive dependency %s: %w", f.module.Name, err)
		}
		used[f.module] = true
	}
	for _, m := range candidates {
		if used[m] {
			log.Printf("vendored transitive dependency %s@%s", m.Name, m.Tag)
		} else {
			log.Printf("skipping transitive dependency %s@%s: none of its files are imported", m.Name, m.Tag)
		}
	}
	return nil
}

type importQueue struct {
	root    string
	present map[string]bool
	seen    map[string]bool
	pending []string
}

func (q *importQueue) add(imports []string) {
	for _, imp := range imports {
		if q.seen[imp] || !filepath.IsLocal(imp) || q.present[filepath.Join(q.root, imp)] || strings.HasPrefix(imp, "google/protobuf/") {
			continue
		}
		q.seen[imp] = true
		q.pending = append(q.pending, imp)
	}
}

func (q *importQueue) resolve(files []*providedFile) ([]plannedFile, error) {
	// Exact registry paths take priority. A suffix (including a bare filename)
	// is usable only when it identifies a single file across all providers.
	provided := make(map[string]*providedFile)
	bySuffix := make(map[string]*providedFile)
	for _, pf := range files {
		name := pf.filename
		if first := provided[name]; first != nil {
			log.Printf("warning: %s is provided by both %s and %s in %q; keeping %s", name, first.module.Name, pf.module.Name, q.root, first.module.Name)
		} else {
			provided[name] = pf
		}
		for _, rest, ok := strings.Cut(name, "/"); ok; _, rest, ok = strings.Cut(rest, "/") {
			if _, exists := bySuffix[rest]; exists {
				bySuffix[rest] = nil
			} else {
				bySuffix[rest] = pf
			}
		}
	}

	selected := make(map[*providedFile]string)
	var plan []plannedFile
	for len(q.pending) > 0 {
		imp := q.pending[0]
		q.pending = q.pending[1:]
		pf := provided[imp]
		if pf == nil {
			// A workspace-relative import already includes the output directory.
			if rel, ok := strings.CutPrefix(imp, filepath.ToSlash(q.root)+"/"); ok {
				if q.present[filepath.FromSlash(imp)] || strings.HasPrefix(rel, "google/protobuf/") {
					continue
				}
				imp = rel
				pf = provided[imp]
			}
		}
		if pf == nil {
			pf = bySuffix[imp]
		}
		if pf == nil {
			continue
		}
		if prev, ok := selected[pf]; ok {
			if prev != imp {
				log.Printf("warning: %s from %s is imported as both %q and %q; keeping %q", pf.filename, pf.module.Name, prev, imp, prev)
			}
			continue
		}
		imports, err := protoImports(pf.filename, pf.content)
		if err != nil {
			return nil, err
		}
		selected[pf] = imp
		plan = append(plan, plannedFile{pf, filepath.Join(q.root, imp)})
		q.add(imports)
	}
	return plan, nil
}
