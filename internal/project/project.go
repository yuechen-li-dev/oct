package project

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yuechen-li-dev/oct/internal/ast"
	"github.com/yuechen-li-dev/oct/internal/concept"
	"github.com/yuechen-li-dev/oct/internal/lex"
	"github.com/yuechen-li-dev/oct/internal/parse"
	"github.com/yuechen-li-dev/oct/internal/pkgmgr"
	"github.com/yuechen-li-dev/oct/internal/source"
)

type WrapperMetadata = pkgmgr.WrapperMetadata
type TransportTypeMetadata = pkgmgr.TransportTypeMetadata

type Package struct {
	Name      string
	Directory string
	Profile   string
	Imports   []string
	Concepts  []ast.ConceptDecl
	Records   []ast.RecordDecl
	Enums     []ast.EnumDecl
	Lets      []ast.PackageLetDecl
	// LetValues contains the closed literals materialized by type checking.
	// Code generation and interpretation never execute the source initializers.
	LetValues map[string]ast.Expr
	Functions []ast.FunctionDecl
	Flows     []ast.FlowDecl
	Wrappers  []WrapperMetadata
}

type Program struct {
	Root        string
	Entry       string
	EntrySource string
	Packages    map[string]Package
	Profile     string
	Parametrics ParametricStats
}

type ParametricStats struct {
	TemplateRecords            int
	TemplateFunctions          int
	TemplateFlows              int
	RecordInstantiations       int
	FunctionInstantiations     int
	FlowInstantiations         int
	SelectorsResolved          int
	InstantiationRequests      int
	ReusedInstantiations       int
	MaximumSpecializationDepth int
	ElaborationNanoseconds     int64
}

func Load(path string) (Program, error) {
	return load(path, false)
}

func LoadForTest(path string) (Program, error) {
	return load(path, true)
}

func LoadForTestWithSelectedFiles(path string, selectedFiles []string) (Program, error) {
	return loadWithSelectedFiles(path, true, selectedFiles)
}

// LoadForTestWithSelectedFilesInPackage loads a generated test entry point from
// outside the source tree while resolving its package from packageDir. This is
// used by lifecycle-scoped compiled test runners so generated sources and
// binaries never need to be written beside user-authored Oct files.
func LoadForTestWithSelectedFilesInPackage(path string, packageDir string, selectedFiles []string) (Program, error) {
	return loadFromFileInPackage(path, packageDir, true, selectedFiles)
}

// LoadWithImportAnchor loads a source file that is stored outside the tree it
// belongs to, such as a fixture copied to a scratch directory. Its imports are
// resolved against the import roots of anchor, the directory the source came
// from, so it can import the libraries of the repository it was taken from.
// Packages beside the original file are not visible: only the file moved.
func LoadWithImportAnchor(path string, anchor string) (Program, error) {
	return loadFromFileAnchored(path, filepath.Dir(path), false, nil, anchor)
}

// LoadForTestWithImportAnchor is LoadWithImportAnchor for a test source: the
// copied file may declare test attributes such as [Artifact].
func LoadForTestWithImportAnchor(path string, anchor string) (Program, error) {
	return loadFromFileAnchored(path, filepath.Dir(path), true, nil, anchor)
}

func load(path string, includeTests bool) (Program, error) {
	return loadWithSelectedFiles(path, includeTests, nil)
}

func loadWithSelectedFiles(path string, includeTests bool, selectedFiles []string) (Program, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Program{}, fmt.Errorf("source file not found: %s", path)
		}
		return Program{}, fmt.Errorf("load source %s: %w", path, err)
	}

	if info.IsDir() {
		return loadFromDir(path, includeTests)
	}
	return loadFromFile(path, includeTests, selectedFiles)
}

func loadFromFile(path string, includeTests bool, explicitSelected []string) (Program, error) {
	return loadFromFileInPackage(path, filepath.Dir(path), includeTests, explicitSelected)
}

func loadFromFileInPackage(path string, packageDir string, includeTests bool, explicitSelected []string) (Program, error) {
	return loadFromFileAnchored(path, packageDir, includeTests, explicitSelected, "")
}

// loadFromFileAnchored is loadFromFileInPackage with the repository import
// roots taken from importAnchor when it is set, and from the load root when
// it is empty.
func loadFromFileAnchored(path string, packageDir string, includeTests bool, explicitSelected []string, importAnchor string) (Program, error) {
	entryFile, err := parseFile(path)
	if err != nil {
		return Program{}, err
	}
	root := packageDir
	if filepath.Base(packageDir) == entryFile.Package {
		root = filepath.Dir(packageDir)
	}
	requireManifests, err := detectManifestedRoot(root)
	if err != nil {
		return Program{}, err
	}
	if includeTests && (filepath.Ext(path) == ".octest" || filepath.Ext(path) == ".oct") {
		requireManifests = false
	}
	if importAnchor == "" {
		importAnchor = root
	}
	builder := builder{
		root:             root,
		repoRoots:        detectRepoRoots(importAnchor),
		includeTests:     includeTests,
		requireManifests: requireManifests,
		packages:         make(map[string]Package),
		visiting:         make(map[string]struct{}),
		visited:          make(map[string]struct{}),
		manifestDeps:     make(map[string]map[string]string),
	}
	if includeTests && (filepath.Ext(path) == ".octest" || filepath.Ext(path) == ".oct") {
		selected := map[string]struct{}{}
		if len(explicitSelected) == 0 {
			explicitSelected = []string{path}
		}
		for _, selectedPath := range explicitSelected {
			absEntry, absErr := filepath.Abs(selectedPath)
			if absErr != nil {
				return Program{}, absErr
			}
			selected[filepath.Clean(absEntry)] = struct{}{}
		}
		builder.selectedFiles = map[string]map[string]struct{}{
			entryFile.Package: selected,
		}
	}
	if err := builder.loadPackage(entryFile.Package, packageDir); err != nil {
		return Program{}, err
	}
	return finishProgram(Program{Root: root, Entry: entryFile.Package, EntrySource: path, Packages: builder.packages})
}

func loadFromDir(root string, includeTests bool) (Program, error) {
	requireManifests, err := detectManifestedRoot(root)
	if err != nil {
		return Program{}, err
	}
	builder := builder{
		root:             root,
		repoRoots:        detectRepoRoots(root),
		includeTests:     includeTests,
		requireManifests: requireManifests,
		packages:         make(map[string]Package),
		visiting:         make(map[string]struct{}),
		visited:          make(map[string]struct{}),
		manifestDeps:     make(map[string]map[string]string),
	}
	mainDir := filepath.Join(root, "Main")
	if _, err := os.Stat(mainDir); err == nil {
		if err := builder.loadPackage("Main", mainDir); err != nil {
			return Program{}, err
		}
		if includeTests {
			if err := builder.loadAllPackagesInRoot(); err != nil {
				return Program{}, err
			}
		}
		return finishProgram(Program{Root: root, Entry: "Main", EntrySource: mainDir, Packages: builder.packages})
	}
	packageName, err := detectSinglePackageName(root, includeTests)
	if err != nil {
		return Program{}, err
	}
	if packageName == "" {
		packageName = "Main"
	}
	if err := builder.loadPackage(packageName, root); err != nil {
		return Program{}, err
	}
	if includeTests {
		if err := builder.loadAllPackagesInRoot(); err != nil {
			return Program{}, err
		}
	}
	return finishProgram(Program{Root: root, Entry: packageName, EntrySource: root, Packages: builder.packages})
}

func finishProgram(program Program) (Program, error) {
	entry := program.Packages[program.Entry]
	packageNames := make([]string, 0, len(program.Packages))
	for name := range program.Packages {
		packageNames = append(packageNames, name)
	}
	sort.Strings(packageNames)
	if entry.Profile == "" {
		for _, name := range packageNames {
			pkg := program.Packages[name]
			if pkg.Profile != "" {
				return Program{}, fmt.Errorf("profile '%s' in package '%s' cannot select the backend; declare it once in entry package '%s'", pkg.Profile, name, program.Entry)
			}
		}
	} else {
		program.Profile = entry.Profile
		for _, name := range packageNames {
			pkg := program.Packages[name]
			if name != program.Entry && pkg.Profile != "" {
				return Program{}, fmt.Errorf("duplicate profile declaration '%s' in compilation unit; entry package '%s' is authoritative", pkg.Profile, program.Entry)
			}
		}
	}
	var err error
	program, err = lowerAsyncFunctions(program)
	if err != nil {
		return Program{}, err
	}
	return elaborateParametrics(program)
}

type manifestValidationResult struct {
	Dependencies map[string]string
	Wrappers     []WrapperMetadata
}

type builder struct {
	root             string
	repoRoots        []string // nearest first; see detectRepoRoots
	includeTests     bool
	requireManifests bool
	packages         map[string]Package
	visiting         map[string]struct{}
	visited          map[string]struct{}
	manifestDeps     map[string]map[string]string
	cachedDeps       map[string]string
	selectedFiles    map[string]map[string]struct{}
	// entryPackage is the first package loaded: the program or the selected
	// test file's package. See validateManifest.
	entryPackage string
}

func (b *builder) loadPackage(packageName string, directory string) error {
	if b.entryPackage == "" {
		b.entryPackage = packageName
	}
	if _, ok := b.visited[packageName]; ok {
		return nil
	}
	if _, ok := b.visiting[packageName]; ok {
		return fmt.Errorf("import cycle detected at package '%s'", packageName)
	}
	b.visiting[packageName] = struct{}{}
	defer delete(b.visiting, packageName)

	files, err := loadPackageFiles(directory, b.includeTests, b.selectedFiles[packageName], packageName)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("unknown package '%s'", packageName)
	}
	manifestInfo, err := b.validateManifest(packageName, directory)
	if err != nil {
		return err
	}
	b.manifestDeps[packageName] = manifestInfo.Dependencies

	pkg := Package{Name: packageName, Directory: directory, Wrappers: manifestInfo.Wrappers}
	importSet := make(map[string]struct{})
	declSet := make(map[string]struct{})
	for _, file := range files {
		if file.Package != packageName {
			return fmt.Errorf("inconsistent package names in directory '%s': expected '%s', got '%s'", directory, packageName, file.Package)
		}
		if file.Profile != "" {
			if pkg.Profile != "" {
				if pkg.Profile == file.Profile {
					return fmt.Errorf("duplicate profile declaration '%s' in package '%s'", file.Profile, packageName)
				}
				return fmt.Errorf("conflicting profile declarations '%s' and '%s' in package '%s'", pkg.Profile, file.Profile, packageName)
			}
			pkg.Profile = file.Profile
		}
		for _, imp := range file.Imports {
			if imp == packageName {
				return fmt.Errorf("package '%s' cannot import itself", packageName)
			}
			importSet[imp] = struct{}{}
		}
		for _, conceptDecl := range file.Concepts {
			if _, exists := declSet[conceptDecl.Name]; exists {
				return fmt.Errorf("duplicate concept declaration '%s' in package '%s'", conceptDecl.Name, packageName)
			}
			declSet[conceptDecl.Name] = struct{}{}
			pkg.Concepts = append(pkg.Concepts, conceptDecl)
		}
		for _, record := range file.Records {
			if _, exists := declSet[record.Name]; exists {
				if record.IsConcept {
					return fmt.Errorf("duplicate concept declaration '%s' in package '%s'", record.Name, packageName)
				}
				return fmt.Errorf("duplicate declaration '%s' in package '%s'", record.Name, packageName)
			}
			declSet[record.Name] = struct{}{}
			pkg.Records = append(pkg.Records, record)
		}
		for _, enumDecl := range file.Enums {
			if _, exists := declSet[enumDecl.Name]; exists {
				return fmt.Errorf("duplicate declaration '%s' in package '%s'", enumDecl.Name, packageName)
			}
			declSet[enumDecl.Name] = struct{}{}
			pkg.Enums = append(pkg.Enums, enumDecl)
		}
		for _, binding := range file.Lets {
			if _, exists := declSet[binding.Name]; exists {
				return fmt.Errorf("%s:%d:%d: duplicate declaration '%s' in package '%s'", binding.SourcePath, binding.Line, binding.Column, binding.Name, packageName)
			}
			declSet[binding.Name] = struct{}{}
			pkg.Lets = append(pkg.Lets, binding)
		}
		for _, fn := range file.Functions {
			if _, exists := declSet[fn.Name]; exists {
				return fmt.Errorf("duplicate declaration '%s' in package '%s'", fn.Name, packageName)
			}
			declSet[fn.Name] = struct{}{}
			pkg.Functions = append(pkg.Functions, fn)
		}
		for _, flow := range file.Flows {
			if _, exists := declSet[flow.Name]; exists {
				return fmt.Errorf("duplicate declaration '%s' in package '%s'", flow.Name, packageName)
			}
			declSet[flow.Name] = struct{}{}
			pkg.Flows = append(pkg.Flows, flow)
		}
	}
	expanded, err := concept.ExpandFile(ast.File{Package: packageName, Concepts: pkg.Concepts, Records: pkg.Records, Enums: pkg.Enums, Lets: pkg.Lets, Functions: pkg.Functions, Flows: pkg.Flows})
	if err != nil {
		return err
	}
	pkg.Concepts = expanded.Concepts
	pkg.Records = expanded.Records
	pkg.Enums = expanded.Enums
	pkg.Lets = expanded.Lets
	pkg.Functions = expanded.Functions
	pkg.Flows = expanded.Flows

	for imp := range importSet {
		pkg.Imports = append(pkg.Imports, imp)
	}
	sort.Strings(pkg.Imports)
	b.packages[packageName] = pkg

	for _, imp := range pkg.Imports {
		importDir, err := b.resolveImportDirectory(packageName, imp)
		if err != nil {
			return err
		}
		if err := b.loadPackage(imp, importDir); err != nil {
			return err
		}
	}

	b.visited[packageName] = struct{}{}
	return nil
}

func (b *builder) loadAllPackagesInRoot() error {
	entries, err := os.ReadDir(b.root)
	if err != nil {
		return fmt.Errorf("read package root %s: %w", b.root, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if isMilestoneDir(entry.Name()) {
			continue
		}
		dir := filepath.Join(b.root, entry.Name())
		files, err := loadPackageFiles(dir, b.includeTests, b.selectedFiles[entry.Name()], entry.Name())
		if err != nil {
			return err
		}
		if len(files) == 0 {
			continue
		}
		if err := b.loadPackage(entry.Name(), dir); err != nil {
			return err
		}
	}
	return nil
}

func loadPackageFiles(directory string, includeTests bool, selected map[string]struct{}, expectedPackage string) ([]ast.File, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read package directory %s: %w", directory, err)
	}
	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			if !isMilestoneDir(entry.Name()) {
				continue
			}
			milestoneDir := filepath.Join(directory, entry.Name())
			milestoneEntries, err := os.ReadDir(milestoneDir)
			if err != nil {
				return nil, fmt.Errorf("read milestone directory %s: %w", milestoneDir, err)
			}
			for _, milestoneEntry := range milestoneEntries {
				if milestoneEntry.IsDir() || milestoneEntry.Name() == "manifest.oct" {
					continue
				}
				name := milestoneEntry.Name()
				if isGeneratedTestRunnerFile(name) && !isExplicitlySelected(selected, filepath.Join(milestoneDir, name)) {
					continue
				}
				ext := filepath.Ext(name)
				if ext != ".oct" && (!includeTests || ext != ".octest") {
					continue
				}
				files = append(files, filepath.Join(milestoneDir, name))
			}
			continue
		}
		if entry.Name() == "manifest.oct" || entry.Name() == pkgmgr.PackageSourceFileName {
			continue
		}
		name := entry.Name()
		if isGeneratedTestRunnerFile(name) && !isExplicitlySelected(selected, filepath.Join(directory, name)) {
			continue
		}
		ext := filepath.Ext(name)
		if ext != ".oct" && (!includeTests || ext != ".octest") {
			continue
		}
		files = append(files, filepath.Join(directory, name))
	}
	sort.Strings(files)
	if len(selected) > 0 {
		filtered := make([]string, 0, len(files))
		for _, candidate := range files {
			if filepath.Ext(candidate) != ".octest" || isExplicitlySelected(selected, candidate) {
				filtered = append(filtered, candidate)
				continue
			}
			parsed, err := parseFile(candidate)
			if err != nil {
				// An explicit file target does not own malformed sibling tests.
				// A selected source that needs a declaration from one will still
				// fail during type checking with an unresolved name.
				continue
			}
			// Selection controls test execution, not the package declaration
			// universe. Include sibling test sources from the same package while
			// preserving intentional fixture isolation across package names.
			if parsed.Package == expectedPackage && contributesSelectedPackageDeclarations(parsed) {
				filtered = append(filtered, candidate)
			}
		}
		files = filtered
		seen := make(map[string]struct{}, len(files))
		for _, candidate := range files {
			absCandidate, err := filepath.Abs(candidate)
			if err != nil {
				return nil, err
			}
			seen[filepath.Clean(absCandidate)] = struct{}{}
		}
		for selectedPath := range selected {
			if _, ok := seen[selectedPath]; ok {
				continue
			}
			ext := filepath.Ext(selectedPath)
			if ext != ".oct" && (!includeTests || ext != ".octest") {
				continue
			}
			files = append(files, selectedPath)
		}
		sort.Strings(files)
	}
	result := make([]ast.File, 0, len(files))
	for _, path := range files {
		parsed, err := parseFile(path)
		if err != nil {
			return nil, err
		}
		result = append(result, parsed)
	}
	return result, nil
}

func contributesSelectedPackageDeclarations(file ast.File) bool {
	for _, record := range file.Records {
		if record.IsTemplate {
			return true
		}
	}
	for _, function := range file.Functions {
		if function.IsTemplate {
			return true
		}
	}
	for _, flow := range file.Flows {
		if flow.IsTemplate {
			return true
		}
	}
	// A sibling .octest with no executable entry point is a support source,
	// equivalent to an .oct file for declaration-universe purposes. Legacy
	// standalone fixture programs commonly reuse package Main and remain
	// isolated because they contain their own test/artifact entry points.
	for _, function := range file.Functions {
		if function.IsFact || function.IsTheory || function.IsArtifact || function.IsBenchmark {
			return false
		}
	}
	return len(file.Concepts)+len(file.Records)+len(file.Enums)+len(file.Functions)+len(file.Flows) > 0
}

func isGeneratedTestRunnerFile(name string) bool {
	return strings.HasPrefix(name, "zz_oct_test_runner_") && filepath.Ext(name) == ".octest"
}

func isExplicitlySelected(selected map[string]struct{}, path string) bool {
	if len(selected) == 0 {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	_, ok := selected[filepath.Clean(absPath)]
	return ok
}

func isMilestoneDir(name string) bool {
	if len(name) < 2 || name[0] != 'M' {
		return false
	}
	offset := 1
	if len(name) >= 3 && name[1] == 'x' {
		offset = 2
	}
	if offset >= len(name) {
		return false
	}
	idx := offset
	for idx < len(name) && name[idx] >= '0' && name[idx] <= '9' {
		idx++
	}
	if idx == offset {
		return false
	}
	if idx == len(name) {
		return true
	}
	for idx < len(name) {
		ch := name[idx]
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') {
			return false
		}
		idx++
	}
	return true
}

func (b *builder) validateManifest(packageName string, directory string) (manifestValidationResult, error) {
	manifestPath := filepath.Join(directory, "manifest.oct")
	if _, err := os.Stat(manifestPath); err != nil {
		if os.IsNotExist(err) {
			if isMilestoneDir(filepath.Base(directory)) && isExperimentFamilyRoot(filepath.Dir(directory)) {
				parentManifestPath := filepath.Join(filepath.Dir(directory), "manifest.oct")
				if _, parentErr := os.Stat(parentManifestPath); parentErr == nil {
					manifestPath = parentManifestPath
				} else if parentErr != nil && !os.IsNotExist(parentErr) {
					return manifestValidationResult{}, fmt.Errorf("read package manifest %s: %w", parentManifestPath, parentErr)
				} else if b.requireManifests {
					return manifestValidationResult{}, missingManifestError(filepath.Dir(directory))
				} else {
					return manifestValidationResult{}, nil
				}
			} else if b.requireManifests {
				return manifestValidationResult{}, missingManifestError(directory)
			} else {
				return manifestValidationResult{}, nil
			}
		} else {
			return manifestValidationResult{}, fmt.Errorf("read package manifest %s: %w", manifestPath, err)
		}
	}
	// The manifest of an imported package is read whenever it exists, and one
	// that is wrong is an error even where a manifest is not required.
	// Dropping it would silently remove the package's wrapper declarations
	// and leave its stub bodies to run.
	//
	// The entry package's manifest is checked only where manifests are
	// required. A file selected on its own runs beside a manifest that is
	// wrong, which cmd/oct's single-file target tests pin, and a milestone
	// directory run on its own borrows a family manifest that names the
	// family and not the milestone's package.
	strict := b.requireManifests || packageName != b.entryPackage
	manifestFile, err := parseFile(manifestPath)
	if err != nil {
		if !strict {
			return manifestValidationResult{}, nil
		}
		return manifestValidationResult{}, err
	}
	if err := validateManifestFile(packageName, manifestFile); err != nil {
		if !strict {
			return manifestValidationResult{}, nil
		}
		return manifestValidationResult{}, err
	}
	metadata, err := pkgmgr.LoadManifestMetadata(manifestPath)
	if err != nil {
		if !strict {
			return manifestValidationResult{}, nil
		}
		return manifestValidationResult{}, err
	}
	return manifestValidationResult{Dependencies: manifestDependencySet(manifestFile), Wrappers: metadata.Wrappers}, nil
}

func (b *builder) resolveImportDirectory(packageName string, importName string) (string, error) {
	searched := make([]string, 0, 4)
	for _, searchRoot := range b.importSearchRoots() {
		candidateDir := filepath.Join(searchRoot, importName)
		searched = append(searched, candidateDir)
		files, err := loadPackageFiles(candidateDir, b.includeTests, b.selectedFiles[importName], importName)
		if err != nil {
			return "", err
		}
		if len(files) > 0 {
			return candidateDir, nil
		}
	}
	if !b.requireManifests {
		diagnostic := fmt.Sprintf("unknown package '%s' imported by package '%s' (active root: %s; searched: %s)",
			importName,
			packageName,
			b.root,
			strings.Join(searched, ", "),
		)
		return "", fmt.Errorf("%s%s", diagnostic, missingManifestSuggestionIfApplicable(b.root))
	}
	deps := b.manifestDeps[packageName]
	if deps == nil {
		return "", fmt.Errorf("unknown package '%s' imported by package '%s' (active root: %s; searched: %s; manifest mode: enabled; dependency declaration: missing)",
			importName,
			packageName,
			b.root,
			strings.Join(searched, ", "),
		)
	}
	version, declared := deps[importName]
	if !declared {
		return "", fmt.Errorf("unknown package '%s' imported by package '%s' (active root: %s; searched: %s; manifest mode: enabled; dependency declaration: missing)",
			importName,
			packageName,
			b.root,
			strings.Join(searched, ", "),
		)
	}
	if version != "" {
		localDir := filepath.Join(b.root, pkgmgr.ProjectPackagesRelDir, importName, version)
		files, err := loadPackageFiles(localDir, b.includeTests, b.selectedFiles[importName], importName)
		if err != nil {
			return "", err
		}
		if len(files) > 0 {
			return localDir, nil
		}
	}
	cachedDir, ok, err := b.resolveCachedDependencyDir(importName)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("unknown package '%s' imported by package '%s' (active root: %s; searched: %s; manifest mode: enabled; dependency declaration: present; package cache: miss)",
			importName,
			packageName,
			b.root,
			strings.Join(searched, ", "),
		)
	}
	return cachedDir, nil
}

func missingManifestError(root string) error {
	return fmt.Errorf("package manifest missing: no manifest.oct found for this Oct package root\n\n%s", missingManifestSuggestion(root))
}

func missingManifestSuggestionIfApplicable(root string) string {
	if hasFileAt(root, "manifest.oct") || !directoryContainsOctSource(root) {
		return ""
	}
	return "\n\nno manifest.oct found for this Oct package root\n\n" + missingManifestSuggestion(root)
}

func missingManifestSuggestion(root string) string {
	clean := filepath.Clean(root)
	if pathContains(clean, "Experiments") {
		return "This looks like an experiment directory. Run:\n  oct init experiment"
	}
	if pathContains(clean, "Libraries") {
		return "This looks like a library directory. Run:\n  oct init library"
	}
	return "This directory contains Oct source/tests but is not initialized as an Oct package.\nIf this is an existing experiment, run:\n  oct init experiment\n\nIf this is an existing library, run:\n  oct init library\n\nFor wrapper libraries, run:\n  oct init wrapper-library"
}

func pathContains(path string, part string) bool {
	for _, elem := range strings.Split(filepath.ToSlash(path), "/") {
		if elem == part {
			return true
		}
	}
	return false
}

func directoryContainsOctSource(root string) bool {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if !isMilestoneDir(entry.Name()) {
				continue
			}
			milestoneEntries, err := os.ReadDir(filepath.Join(root, entry.Name()))
			if err != nil {
				continue
			}
			for _, milestoneEntry := range milestoneEntries {
				if !milestoneEntry.IsDir() && isOctSourceFile(milestoneEntry.Name()) {
					return true
				}
			}
			continue
		}
		if isOctSourceFile(entry.Name()) {
			return true
		}
	}
	return false
}

func isOctSourceFile(name string) bool {
	ext := filepath.Ext(name)
	return ext == ".oct" || ext == ".octest"
}

func (b *builder) importSearchRoots() []string {
	roots := []string{b.root}
	if experimentFamilyRoot, ok := containingExperimentFamilyRoot(b.root); ok {
		roots = append(roots, experimentFamilyRoot)
	}
	for _, repoRoot := range b.repoRoots {
		for _, name := range []string{"Libraries", "Packages"} {
			root := filepath.Join(repoRoot, name)
			if !hasDirectoryNamed(repoRoot, name) {
				continue
			}
			roots = append(roots, root)
		}
	}
	return dedupePaths(roots)
}

func containingExperimentFamilyRoot(root string) (string, bool) {
	clean := filepath.Clean(root)
	base := filepath.Base(clean)
	if !isMilestoneDir(base) && base != "Shared" {
		return "", false
	}
	parent := filepath.Dir(clean)
	if parent == "." || parent == clean {
		return "", false
	}
	if !isExperimentFamilyRoot(parent) {
		return "", false
	}
	return parent, true
}

func isExperimentFamilyRoot(dir string) bool {
	return hasFileAt(dir, "manifest.oct") && hasFileAt(dir, "REPORT.md")
}

func hasFileAt(root string, name string) bool {
	info, err := os.Stat(filepath.Join(root, name))
	return err == nil && !info.IsDir()
}

func (b *builder) resolveCachedDependencyDir(importName string) (string, bool, error) {
	if b.cachedDeps == nil {
		cachedDeps, err := loadCachedDependencyPaths()
		if err != nil {
			return "", false, err
		}
		b.cachedDeps = cachedDeps
	}
	dir, ok := b.cachedDeps[importName]
	return dir, ok, nil
}

func loadCachedDependencyPaths() (map[string]string, error) {
	manager, err := pkgmgr.NewManager()
	if err != nil {
		return nil, fmt.Errorf("resolve package cache: %w", err)
	}
	entries, err := manager.List()
	if err != nil {
		return nil, fmt.Errorf("read package cache index: %w", err)
	}
	byName := make(map[string]string, len(entries))
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			continue
		}
		if _, exists := byName[name]; exists {
			continue
		}
		byName[name] = entry.Path
	}
	return byName, nil
}

func detectManifestedRoot(root string) (bool, error) {
	if _, err := os.Stat(filepath.Join(root, "manifest.oct")); err == nil {
		return true, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, fmt.Errorf("read package root %s: %w", root, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name(), "manifest.oct")
		if _, err := os.Stat(path); err == nil {
			return true, nil
		}
	}
	return false, nil
}

func detectSinglePackageName(root string, includeTests bool) (string, error) {
	files, err := loadPackageFiles(root, includeTests, nil, "")
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", nil
	}
	packageName := files[0].Package
	for _, file := range files[1:] {
		if file.Package != packageName {
			return "", fmt.Errorf("inconsistent package names in directory '%s': expected '%s', got '%s'", root, packageName, file.Package)
		}
	}
	return packageName, nil
}

// detectRepoRoot returns the nearest ancestor of start that holds an import
// root, or "" when there is none.
func detectRepoRoot(start string) string {
	if roots := detectRepoRoots(start); len(roots) > 0 {
		return roots[0]
	}
	return ""
}

// detectRepoRoots returns the directories whose `Libraries/` and `Packages/`
// an import is resolved against, nearest first.
//
// A `Libraries/` directory marks a repository: it is where the standard
// libraries live. The walk upward stops at the first ancestor that has one.
// An ancestor on the way that has only `Packages/` is searched first and does
// not end the walk, so a nested package directory adds packages without
// hiding the repository's libraries. When no ancestor has `Libraries/`, the
// nearest `Packages/` is the only root.
func detectRepoRoots(start string) []string {
	var roots []string
	current := start
	for {
		if hasRepoImportRoots(current) {
			roots = append(roots, current)
			if hasDirectoryNamed(current, "Libraries") {
				return roots
			}
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	if len(roots) > 1 {
		return roots[:1]
	}
	return roots
}

func hasRepoImportRoots(root string) bool {
	return hasDirectoryNamed(root, "Libraries") || hasDirectoryNamed(root, "Packages")
}

// hasDirectoryNamed reports whether root has a directory with exactly this
// name. The comparison is deliberately case-sensitive: on Windows
// os.Stat("Libraries") would also match an implementation directory named
// "libraries", incorrectly pinning nested packages below internal/.
func hasDirectoryNamed(root string, name string) bool {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Name() == name && entry.IsDir() {
			return true
		}
	}
	return false
}

func dedupePaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		clean := filepath.Clean(path)
		if _, exists := seen[clean]; exists {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func parseFile(path string) (ast.File, error) {
	file, err := source.Load(path)
	if err != nil {
		return ast.File{}, err
	}
	lexed, err := lex.Analyze(file)
	if err != nil {
		return ast.File{}, err
	}
	parsed, err := parse.BuildFile(lexed)
	if err != nil {
		if strings.Contains(err.Error(), "missing package declaration") {
			return ast.File{}, fmt.Errorf("missing package declaration")
		}
		return ast.File{}, err
	}
	return parsed, nil
}
