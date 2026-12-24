package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/tools/go/packages"
)

type Options struct {
	RootDir     string
	OutDir      string
	OutPkgName  string
	OutFileName string

	// имя генерируемой функции
	InitFuncName string

	// Safety net for slow/hanging loads.
	LoadTimeout time.Duration
}

var (
	reDIName   = regexp.MustCompile(`di:name\(([^)]+)\)`)
	reDIByName = regexp.MustCompile(`di:by_name\(([^)]+)\)`)
)

type Constructor struct {
	DIName   string
	IsMain   bool
	PkgPath  string
	PkgName  string
	FuncName string
	Exported bool

	Sig         *types.Signature
	ProvideType types.Type
	HasCleanup  bool
	HasError    bool

	Params []Param
}

type Param struct {
	Name            string
	Type            types.Type
	ByName          string
	ResolvedDepName string
}

type ExternalInput struct {
	Name string
	Type types.Type
}

func Generate(opts Options) error {
	if opts.RootDir == "" {
		return errors.New("RootDir is required")
	}
	if opts.OutDir == "" {
		return errors.New("OutDir is required")
	}
	if opts.OutPkgName == "" {
		opts.OutPkgName = "di"
	}
	if opts.OutFileName == "" {
		opts.OutFileName = "providers_gen.go"
	}
	if opts.InitFuncName == "" {
		opts.InitFuncName = "Initialize"
	}
	if opts.LoadTimeout <= 0 {
		opts.LoadTimeout = 5 * time.Minute
	}

	fset := token.NewFileSet()

	ctx, cancel := context.WithTimeout(context.Background(), opts.LoadTimeout)
	defer cancel()

	cfg := &packages.Config{
		Context: ctx,
		Dir:     opts.RootDir,
		Fset:    fset,
		Tests:   false,
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedSyntax |
			packages.NeedTypes |
			packages.NeedTypesInfo,
	}

	patterns, err := scanDirsWithDITags(opts.RootDir, fset, opts.OutDir)
	if err != nil {
		return fmt.Errorf("scan dirs: %w", err)
	}
	if len(patterns) == 0 {
		return fmt.Errorf("no constructors with //di:new or //di:main found under %s", opts.RootDir)
	}

	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return fmt.Errorf("packages.Load: %w", err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		return fmt.Errorf("packages contain errors")
	}

	ctors, err := findConstructors(fset, pkgs)
	if err != nil {
		return err
	}
	if len(ctors) == 0 {
		return fmt.Errorf("no constructors with //di:new or //di:main found under %s", opts.RootDir)
	}

	byName := make(map[string]*Constructor)
	var mains []*Constructor

	for _, c := range ctors {
		if c.DIName == "" {
			return fmt.Errorf("%s.%s: missing directive //di:name(...)", c.PkgPath, c.FuncName)
		}
		if _, exists := byName[c.DIName]; exists {
			return fmt.Errorf("duplicate //di:name(%s)", c.DIName)
		}
		byName[c.DIName] = c
		if c.IsMain {
			mains = append(mains, c)
		}
	}

	if len(mains) == 0 {
		return fmt.Errorf("no constructor marked with //di:main")
	}
	if len(mains) > 1 {
		var list []string
		for _, m := range mains {
			list = append(list, fmt.Sprintf("%s (%s.%s)", m.DIName, m.PkgPath, m.FuncName))
		}
		sort.Strings(list)
		return fmt.Errorf("multiple constructors marked with //di:main: %s", strings.Join(list, ", "))
	}
	mainCtor := mains[0]

	if err := resolveDependencies(ctors, byName); err != nil {
		return err
	}

	graph := make(map[string][]string)
	for _, c := range ctors {
		for _, p := range c.Params {
			if p.ResolvedDepName != "" {
				graph[c.DIName] = append(graph[c.DIName], p.ResolvedDepName)
			}
		}
	}
	if err := detectCycle(graph); err != nil {
		return err
	}

	reachable, err := topoFromMain(mainCtor, byName)
	if err != nil {
		return err
	}

	for _, c := range reachable {
		if !c.Exported {
			return fmt.Errorf("%s.%s: constructor must be exported to be used from generated package", c.PkgPath, c.FuncName)
		}
	}

	externalInputs := collectExternalInputs(reachable)

	src, err := generateInitFile(reachable, mainCtor, externalInputs, byName, opts)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return fmt.Errorf("mkdir outdir: %w", err)
	}
	outPath := filepath.Join(opts.OutDir, opts.OutFileName)
	if err := os.WriteFile(outPath, src, 0o644); err != nil {
		return fmt.Errorf("write: %w", err)
	}

	return nil
}

func scanDirsWithDITags(root string, fset *token.FileSet, outDir string) ([]string, error) {
	dirs := map[string]struct{}{}

	absRoot, _ := filepath.Abs(root)
	absOut := ""
	if outDir != "" {
		if a, err := filepath.Abs(outDir); err == nil {
			absOut = a
		}
	}

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			base := filepath.Base(p)
			if base == ".git" || base == "vendor" {
				return fs.SkipDir
			}
			if absOut != "" {
				ap, _ := filepath.Abs(p)
				if ap == absOut {
					return fs.SkipDir
				}
			}
			return nil
		}

		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", p, err)
		}

		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.Contains(c.Text, "di:new") || strings.Contains(c.Text, "di:main") {
					dirs[filepath.Dir(p)] = struct{}{}
					return nil
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	var patterns []string
	for dir := range dirs {
		absDir, _ := filepath.Abs(dir)
		rel, err := filepath.Rel(absRoot, absDir)
		if err != nil {
			return nil, err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			patterns = append(patterns, ".")
		} else {
			patterns = append(patterns, "./"+rel)
		}
	}

	sort.Strings(patterns)
	return patterns, nil
}

func findConstructors(fset *token.FileSet, pkgs []*packages.Package) ([]*Constructor, error) {
	var ctors []*Constructor

	for _, p := range pkgs {
		if p.Types == nil || p.TypesInfo == nil {
			continue
		}

		for _, f := range p.Syntax {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Recv != nil || fd.Doc == nil {
					continue
				}

				hasCtor, isMain, diName := parseDirectives(fd.Doc.List)
				if !hasCtor {
					continue
				}

				obj, ok := p.TypesInfo.Defs[fd.Name].(*types.Func)
				if !ok {
					continue
				}

				sig, ok := obj.Type().(*types.Signature)
				if !ok {
					continue
				}

				provide, hasCleanup, hasError, err := parseResults(sig)
				if err != nil {
					return nil, fmt.Errorf("%s.%s: %w", p.PkgPath, fd.Name.Name, err)
				}

				params, err := parseParamsFromASTAndSig(fset, fd, sig)
				if err != nil {
					return nil, fmt.Errorf("%s.%s: %w", p.PkgPath, fd.Name.Name, err)
				}

				ctors = append(ctors, &Constructor{
					DIName:      diName,
					IsMain:      isMain,
					PkgPath:     p.PkgPath,
					PkgName:     p.Name,
					FuncName:    fd.Name.Name,
					Exported:    ast.IsExported(fd.Name.Name),
					Sig:         sig,
					ProvideType: provide,
					HasCleanup:  hasCleanup,
					HasError:    hasError,
					Params:      params,
				})
			}
		}
	}

	return ctors, nil
}

func parseDirectives(comments []*ast.Comment) (hasCtor bool, isMain bool, diName string) {
	for _, comment := range comments {
		text := comment.Text

		if strings.HasPrefix(text, "//") {
			text = strings.TrimSpace(text[2:])
			if strings.Contains(text, "di:new") {
				hasCtor = true
			}
			if strings.Contains(text, "di:main") {
				hasCtor = true
				isMain = true
			}
			if m := reDIName.FindStringSubmatch(text); m != nil {
				diName = strings.TrimSpace(m[1])
			}
			continue
		}

		if strings.HasPrefix(text, "/*") {
			text = strings.TrimPrefix(text, "/*")
			text = strings.TrimSuffix(text, "*/")
			lines := strings.Split(text, "\n")
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if strings.Contains(line, "di:new") {
					hasCtor = true
				}
				if strings.Contains(line, "di:main") {
					hasCtor = true
					isMain = true
				}
				if m := reDIName.FindStringSubmatch(line); m != nil {
					diName = strings.TrimSpace(m[1])
				}
			}
		}
	}

	return hasCtor, isMain, diName
}

func parseResults(sig *types.Signature) (provide types.Type, hasCleanup bool, hasError bool, err error) {
	res := sig.Results()
	if res == nil || res.Len() == 0 {
		return nil, false, false, fmt.Errorf("constructor must return at least 1 value")
	}

	switch res.Len() {
	case 1:
		return res.At(0).Type(), false, false, nil
	case 2:
		if !isErrorType(res.At(1).Type()) {
			return nil, false, false, fmt.Errorf("2nd result must be error")
		}
		return res.At(0).Type(), false, true, nil
	case 3:
		if !isCleanupFuncType(res.At(1).Type()) {
			return nil, false, false, fmt.Errorf("2nd result must be func() cleanup")
		}
		if !isErrorType(res.At(2).Type()) {
			return nil, false, false, fmt.Errorf("3rd result must be error")
		}
		return res.At(0).Type(), true, true, nil
	default:
		return nil, false, false, fmt.Errorf("unsupported results count: %d", res.Len())
	}
}

func isErrorType(t types.Type) bool {
	if t.String() == "error" {
		return true
	}
	if named, ok := t.(*types.Named); ok && named.Obj() != nil {
		return named.Obj().Name() == "error" && named.Obj().Pkg() == nil
	}
	return false
}

func isCleanupFuncType(t types.Type) bool {
	sig, ok := t.(*types.Signature)
	if !ok {
		return false
	}
	return sig.Params().Len() == 0 && sig.Results().Len() == 0
}

func parseParamsFromASTAndSig(fset *token.FileSet, fd *ast.FuncDecl, sig *types.Signature) ([]Param, error) {
	if fd.Type.Params == nil || len(fd.Type.Params.List) == 0 {
		return nil, nil
	}

	var params []Param
	paramIndex := 0
	autoNameCounter := 0

	nextAuto := func() string {
		n := fmt.Sprintf("p%d", autoNameCounter)
		autoNameCounter++
		return n
	}

	for _, field := range fd.Type.Params.List {
		byName, err := extractByNameDirective(fset, field)
		if err != nil {
			return nil, err
		}

		if len(field.Names) == 0 {
			if paramIndex >= sig.Params().Len() {
				return nil, fmt.Errorf("param index mismatch")
			}
			paramType := sig.Params().At(paramIndex).Type()
			paramIndex++

			params = append(params, Param{
				Name:   nextAuto(),
				Type:   paramType,
				ByName: byName,
			})
			continue
		}

		for _, name := range field.Names {
			if paramIndex >= sig.Params().Len() {
				return nil, fmt.Errorf("param index mismatch")
			}
			paramType := sig.Params().At(paramIndex).Type()
			paramIndex++

			pname := name.Name
			if pname == "_" {
				pname = nextAuto()
			}

			params = append(params, Param{
				Name:   pname,
				Type:   paramType,
				ByName: byName,
			})
		}
	}

	return params, nil
}

func extractByNameDirective(fset *token.FileSet, field *ast.Field) (string, error) {
	parseText := func(text string) string {
		if m := reDIByName.FindStringSubmatch(text); m != nil {
			return strings.TrimSpace(m[1])
		}
		return ""
	}

	if field.Doc != nil {
		for _, comment := range field.Doc.List {
			if v := parseText(comment.Text); v != "" {
				return v, nil
			}
		}
	}

	if field.Comment != nil {
		for _, comment := range field.Comment.List {
			if v := parseText(comment.Text); v != "" {
				return v, nil
			}
		}
	}

	pos := fset.Position(field.Pos())
	end := fset.Position(field.End())

	if pos.Filename == "" || end.Filename == "" || pos.Filename != end.Filename {
		return "", nil
	}

	src, err := os.ReadFile(pos.Filename)
	if err != nil {
		return "", fmt.Errorf("read source file %s: %w", pos.Filename, err)
	}

	lines := strings.Split(string(src), "\n")
	if pos.Line < 1 || pos.Line > len(lines) {
		return "", nil
	}

	for i := pos.Line - 2; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])

		if line == "" {
			break
		}
		if strings.HasPrefix(line, "//") {
			if v := parseText(line); v != "" {
				return v, nil
			}
			continue
		}
		break
	}

	line := lines[pos.Line-1]
	if idx := strings.Index(line, "//"); idx >= 0 {
		if v := parseText(line[idx:]); v != "" {
			return v, nil
		}
	}

	return "", nil
}

func resolveDependencies(ctors []*Constructor, byName map[string]*Constructor) error {
	for _, c := range ctors {
		for i := range c.Params {
			p := &c.Params[i]

			if p.ByName != "" {
				dep := byName[p.ByName]
				if dep == nil {
					return fmt.Errorf("%s.%s: param %s references unknown provider name %q",
						c.PkgPath, c.FuncName, p.Name, p.ByName)
				}
				if !types.AssignableTo(dep.ProvideType, p.Type) && !types.Identical(dep.ProvideType, p.Type) {
					return fmt.Errorf("%s.%s: param %s with type %s is not assignable from provider %q with type %s",
						c.PkgPath, c.FuncName, p.Name, typeDebugString(p.Type), dep.DIName, typeDebugString(dep.ProvideType))
				}
				p.ResolvedDepName = dep.DIName
				continue
			}

			var matches []*Constructor
			for _, cand := range ctors {
				if types.AssignableTo(cand.ProvideType, p.Type) || types.Identical(cand.ProvideType, p.Type) {
					matches = append(matches, cand)
				}
			}

			if len(matches) == 1 {
				p.ResolvedDepName = matches[0].DIName
				continue
			}

			if len(matches) > 1 {
				var names []string
				for _, m := range matches {
					names = append(names, fmt.Sprintf("%s (%s.%s)", m.DIName, m.PkgPath, m.FuncName))
				}
				sort.Strings(names)
				return fmt.Errorf("%s.%s: param %s has ambiguous dependency for type %s: %s; use //di:by_name(...)",
					c.PkgPath, c.FuncName, p.Name, typeDebugString(p.Type), strings.Join(names, ", "))
			}

			// иначе это внешний аргумент Initialize(...)
		}
	}
	return nil
}

func detectCycle(graph map[string][]string) error {
	color := make(map[string]int)
	var stack []string

	indexInStack := func(x string) int {
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i] == x {
				return i
			}
		}
		return -1
	}

	var dfs func(string) error
	dfs = func(u string) error {
		color[u] = 1
		stack = append(stack, u)

		for _, v := range graph[u] {
			if color[v] == 0 {
				if err := dfs(v); err != nil {
					return err
				}
			} else if color[v] == 1 {
				i := indexInStack(v)
				cycle := append(stack[i:], v)
				return fmt.Errorf("recursive DI detected: %s", strings.Join(cycle, " -> "))
			}
		}

		stack = stack[:len(stack)-1]
		color[u] = 2
		return nil
	}

	var nodes []string
	for u := range graph {
		nodes = append(nodes, u)
	}
	sort.Strings(nodes)

	for _, u := range nodes {
		if color[u] == 0 {
			if err := dfs(u); err != nil {
				return err
			}
		}
	}
	return nil
}

func topoFromMain(mainCtor *Constructor, byName map[string]*Constructor) ([]*Constructor, error) {
	visited := map[string]bool{}
	var order []*Constructor

	var visit func(c *Constructor) error
	visit = func(c *Constructor) error {
		if visited[c.DIName] {
			return nil
		}
		visited[c.DIName] = true

		for _, p := range c.Params {
			if p.ResolvedDepName == "" {
				continue
			}
			dep := byName[p.ResolvedDepName]
			if dep == nil {
				return fmt.Errorf("internal: missing dependency %q", p.ResolvedDepName)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}

		order = append(order, c)
		return nil
	}

	if err := visit(mainCtor); err != nil {
		return nil, err
	}
	return order, nil
}

func collectExternalInputs(order []*Constructor) []ExternalInput {
	var result []ExternalInput

	for _, c := range order {
		for _, p := range c.Params {
			if p.ResolvedDepName != "" {
				continue
			}
			if hasType(result, p.Type) {
				continue
			}
			result = append(result, ExternalInput{
				Name: p.Name,
				Type: p.Type,
			})
		}
	}

	return result
}

func hasType(inputs []ExternalInput, t types.Type) bool {
	for _, in := range inputs {
		if types.Identical(in.Type, t) {
			return true
		}
	}
	return false
}

func generateInitFile(
	reachable []*Constructor,
	mainCtor *Constructor,
	externalInputs []ExternalInput,
	byName map[string]*Constructor,
	opts Options,
) ([]byte, error) {
	imports := map[string]string{}
	pathToAlias := map[string]string{}

	qual := func(pkg *types.Package) string {
		if pkg == nil {
			return ""
		}
		return ensureImportAlias(pkg.Path(), pkg.Name(), imports, pathToAlias)
	}

	// Подтягиваем алиасы пакетов конструкторов.
	for _, c := range reachable {
		ensureImportAlias(c.PkgPath, c.PkgName, imports, pathToAlias)
	}

	// Прогреваем импорты по типам сигнатуры Initialize.
	mainTypeStr, err := renderType(mainCtor.ProvideType, qual)
	if err != nil {
		return nil, fmt.Errorf("%s.%s return type: %w", mainCtor.PkgPath, mainCtor.FuncName, err)
	}
	for _, in := range externalInputs {
		if _, err := renderType(in.Type, qual); err != nil {
			return nil, fmt.Errorf("external input %q type: %w", in.Name, err)
		}
	}

	forbidden := make(map[string]bool, len(imports)+32)
	for alias := range imports {
		forbidden[alias] = true
	}
	for kw := range goKeywords() {
		forbidden[kw] = true
	}

	usedInputNames := map[string]bool{}
	inputVarByType := map[string]string{}
	typeByID := map[string]types.Type{}

	for _, in := range externalInputs {
		base := sanitizeIdent(in.Name)
		if base == "" || base == "unnamed" {
			base = "arg"
		}
		name := makeSafeLocalIdent(base, forbidden, usedInputNames)
		id := typeID(in.Type)
		inputVarByType[id] = name
		typeByID[id] = in.Type
	}

	usedLocalNames := map[string]bool{}
	for name := range usedInputNames {
		usedLocalNames[name] = true
	}

	varVarByCtor := map[string]string{}
	cleanupVarByCtor := map[string]string{}

	for _, c := range reachable {
		base := "v" + sanitizeIdent(c.DIName)
		if base == "v" || base == "vunnamed" {
			base = "v"
		}
		varVarByCtor[c.DIName] = makeSafeLocalIdent(base, forbidden, usedLocalNames)

		if c.HasCleanup {
			cbase := "cleanup" + sanitizeIdent(c.DIName)
			cleanupVarByCtor[c.DIName] = makeSafeLocalIdent(cbase, forbidden, usedLocalNames)
		}
	}

	needError := false
	needCleanup := false
	for _, c := range reachable {
		if c.HasError {
			needError = true
		}
		if c.HasCleanup {
			needCleanup = true
		}
	}

	var body bytes.Buffer

	body.WriteString(fmt.Sprintf("func %s(", opts.InitFuncName))
	for i, in := range externalInputs {
		if i > 0 {
			body.WriteString(", ")
		}
		typeStr, err := renderType(in.Type, qual)
		if err != nil {
			return nil, err
		}
		body.WriteString(fmt.Sprintf("%s %s", inputVarByType[typeID(in.Type)], typeStr))
	}
	body.WriteString(") ")

	switch {
	case needCleanup:
		body.WriteString(fmt.Sprintf("(%s, func(), error) {\n", mainTypeStr))
	case needError:
		body.WriteString(fmt.Sprintf("(%s, error) {\n", mainTypeStr))
	default:
		body.WriteString(fmt.Sprintf("%s {\n", mainTypeStr))
	}

	if needCleanup {
		body.WriteString("\tvar cleanupFns []func()\n")
		body.WriteString("\tcleanup := func() {\n")
		body.WriteString("\t\tfor i := len(cleanupFns) - 1; i >= 0; i-- {\n")
		body.WriteString("\t\t\tif cleanupFns[i] != nil {\n")
		body.WriteString("\t\t\t\tcleanupFns[i]()\n")
		body.WriteString("\t\t\t}\n")
		body.WriteString("\t\t}\n")
		body.WriteString("\t}\n\n")
	}

	for _, c := range reachable {
		pkgAlias := pathToAlias[c.PkgPath]
		if pkgAlias == "" {
			return nil, fmt.Errorf("internal: no alias for package %s", c.PkgPath)
		}

		var args []string
		for _, p := range c.Params {
			if p.ResolvedDepName != "" {
				v := varVarByCtor[p.ResolvedDepName]
				if v == "" {
					return nil, fmt.Errorf("internal: no var for dependency %q", p.ResolvedDepName)
				}
				args = append(args, v)
				continue
			}

			v := inputVarByType[typeID(p.Type)]
			if v == "" {
				return nil, fmt.Errorf("internal: no external input var for type %s", typeDebugString(p.Type))
			}
			args = append(args, v)
		}

		call := fmt.Sprintf("%s.%s(%s)", pkgAlias, c.FuncName, strings.Join(args, ", "))

		switch {
		case !c.HasCleanup && !c.HasError:
			body.WriteString(fmt.Sprintf("\t%s := %s\n", varVarByCtor[c.DIName], call))

		case !c.HasCleanup && c.HasError:
			body.WriteString(fmt.Sprintf("\t%s, err := %s\n", varVarByCtor[c.DIName], call))
			writeErrorReturn(&body, mainTypeStr, needCleanup)
			body.WriteString("\n")

		case c.HasCleanup && c.HasError:
			cleanupVar := cleanupVarByCtor[c.DIName]
			body.WriteString(fmt.Sprintf("\t%s, %s, err := %s\n", varVarByCtor[c.DIName], cleanupVar, call))
			writeErrorReturn(&body, mainTypeStr, needCleanup)
			body.WriteString(fmt.Sprintf("\tif %s != nil {\n", cleanupVar))
			body.WriteString(fmt.Sprintf("\t\tcleanupFns = append(cleanupFns, %s)\n", cleanupVar))
			body.WriteString("\t}\n")

		default:
			return nil, fmt.Errorf("unsupported result signature for %s", c.DIName)
		}

		body.WriteString("\n")
	}

	mainVar := varVarByCtor[mainCtor.DIName]
	switch {
	case needCleanup:
		body.WriteString(fmt.Sprintf("\treturn %s, cleanup, nil\n", mainVar))
	case needError:
		body.WriteString(fmt.Sprintf("\treturn %s, nil\n", mainVar))
	default:
		body.WriteString(fmt.Sprintf("\treturn %s\n", mainVar))
	}
	body.WriteString("}\n")

	var buf bytes.Buffer
	buf.WriteString("// Code generated by digen. DO NOT EDIT.\n\n")
	buf.WriteString("package " + opts.OutPkgName + "\n\n")

	if len(imports) > 0 {
		writeImports(&buf, imports)
		buf.WriteString("\n")
	}

	buf.Write(body.Bytes())

	src, err := format.Source(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("format: %w\n---\n%s", err, buf.String())
	}
	return src, nil
}

func writeErrorReturn(buf *bytes.Buffer, mainTypeStr string, needCleanup bool) {
	buf.WriteString("\tif err != nil {\n")
	buf.WriteString(fmt.Sprintf("\t\tvar zero %s\n", mainTypeStr))
	if needCleanup {
		buf.WriteString("\t\tcleanup()\n")
		buf.WriteString("\t\treturn zero, nil, err\n")
	} else {
		buf.WriteString("\t\treturn zero, err\n")
	}
	buf.WriteString("\t}\n")
}

func goKeywords() map[string]struct{} {
	return map[string]struct{}{
		"break": {}, "default": {}, "func": {}, "interface": {}, "select": {},
		"case": {}, "defer": {}, "go": {}, "map": {}, "struct": {},
		"chan": {}, "else": {}, "goto": {}, "package": {}, "switch": {},
		"const": {}, "fallthrough": {}, "if": {}, "range": {}, "type": {},
		"continue": {}, "for": {}, "import": {}, "return": {}, "var": {},
	}
}

func ensureImportAlias(importPath, pkgName string, imports map[string]string, pathToAlias map[string]string) string {
	if alias, exists := pathToAlias[importPath]; exists {
		return alias
	}

	base := pkgName
	if base == "" {
		base = path.Base(importPath)
	}

	alias := sanitizeIdent(base)
	if alias == "" || alias == "unnamed" {
		alias = "pkg"
	}

	original := alias
	counter := 1
	for {
		if _, exists := imports[alias]; !exists {
			break
		}
		alias = fmt.Sprintf("%s%d", original, counter)
		counter++
	}

	imports[alias] = importPath
	pathToAlias[importPath] = alias
	return alias
}

func writeImports(buf *bytes.Buffer, imports map[string]string) {
	buf.WriteString("import (\n")

	var aliases []string
	for alias := range imports {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	for _, alias := range aliases {
		importPath := imports[alias]
		if alias == path.Base(importPath) {
			buf.WriteString(fmt.Sprintf("\t%q\n", importPath))
		} else {
			buf.WriteString(fmt.Sprintf("\t%s %q\n", alias, importPath))
		}
	}

	buf.WriteString(")\n")
}

func makeSafeLocalIdent(base string, forbidden, used map[string]bool) string {
	if base == "" {
		base = "v"
	}

	name := base
	if forbidden[name] || used[name] {
		i := 1
		for {
			cand := fmt.Sprintf("%s%d", base, i)
			if !forbidden[cand] && !used[cand] {
				name = cand
				break
			}
			i++
		}
	}

	used[name] = true
	return name
}

func renderType(t types.Type, qual func(*types.Package) string) (string, error) {
	switch tt := t.(type) {
	case *types.Basic:
		return tt.Name(), nil

	case *types.Pointer:
		s, err := renderType(tt.Elem(), qual)
		if err != nil {
			return "", err
		}
		return "*" + s, nil

	case *types.Slice:
		s, err := renderType(tt.Elem(), qual)
		if err != nil {
			return "", err
		}
		return "[]" + s, nil

	case *types.Array:
		s, err := renderType(tt.Elem(), qual)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("[%d]%s", tt.Len(), s), nil

	case *types.Map:
		k, err := renderType(tt.Key(), qual)
		if err != nil {
			return "", err
		}
		v, err := renderType(tt.Elem(), qual)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("map[%s]%s", k, v), nil

	case *types.Chan:
		s, err := renderType(tt.Elem(), qual)
		if err != nil {
			return "", err
		}
		switch tt.Dir() {
		case types.SendOnly:
			return "chan<- " + s, nil
		case types.RecvOnly:
			return "<-chan " + s, nil
		default:
			return "chan " + s, nil
		}

	case *types.Named:
		obj := tt.Obj()
		if obj == nil {
			return types.TypeString(t, qual), nil
		}
		if obj.Pkg() == nil {
			return obj.Name(), nil
		}
		if obj.Exported() {
			return qual(obj.Pkg()) + "." + obj.Name(), nil
		}
		if iface, ok := tt.Underlying().(*types.Interface); ok {
			return renderInterfaceLiteral(iface, qual)
		}
		return "", fmt.Errorf("unexported non-interface type %s.%s cannot be referenced from generated package",
			obj.Pkg().Path(), obj.Name())

	case *types.Interface:
		return renderInterfaceLiteral(tt, qual)

	case *types.Signature:
		return renderSignature(tt, qual)

	default:
		return types.TypeString(t, qual), nil
	}
}

func renderInterfaceLiteral(it *types.Interface, qual func(*types.Package) string) (string, error) {
	it = it.Complete()

	type method struct {
		name string
		sig  *types.Signature
	}
	var methods []method

	for i := 0; i < it.NumMethods(); i++ {
		m := it.Method(i)
		sig, _ := m.Type().(*types.Signature)
		methods = append(methods, method{
			name: m.Name(),
			sig:  sig,
		})
	}

	sort.Slice(methods, func(i, j int) bool {
		return methods[i].name < methods[j].name
	})

	var b strings.Builder
	b.WriteString("interface{")

	if len(methods) > 0 {
		b.WriteString("\n")
		for _, m := range methods {
			sigStr, err := renderSignature(m.sig, qual)
			if err != nil {
				return "", err
			}
			b.WriteString("\t")
			b.WriteString(m.name)
			b.WriteString(strings.TrimPrefix(sigStr, "func"))
			b.WriteString("\n")
		}
	}

	b.WriteString("}")
	return b.String(), nil
}

func renderSignature(sig *types.Signature, qual func(*types.Package) string) (string, error) {
	var b strings.Builder
	b.WriteString("func(")

	params := sig.Params()
	for i := 0; i < params.Len(); i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		pt := params.At(i).Type()
		if sig.Variadic() && i == params.Len()-1 {
			if s, ok := pt.(*types.Slice); ok {
				elem, err := renderType(s.Elem(), qual)
				if err != nil {
					return "", err
				}
				b.WriteString("..." + elem)
				continue
			}
		}
		ps, err := renderType(pt, qual)
		if err != nil {
			return "", err
		}
		b.WriteString(ps)
	}
	b.WriteString(")")

	results := sig.Results()
	switch results.Len() {
	case 0:
		return b.String(), nil
	case 1:
		rs, err := renderType(results.At(0).Type(), qual)
		if err != nil {
			return "", err
		}
		b.WriteString(" ")
		b.WriteString(rs)
		return b.String(), nil
	default:
		b.WriteString(" (")
		for i := 0; i < results.Len(); i++ {
			if i > 0 {
				b.WriteString(", ")
			}
			rs, err := renderType(results.At(i).Type(), qual)
			if err != nil {
				return "", err
			}
			b.WriteString(rs)
		}
		b.WriteString(")")
		return b.String(), nil
	}
}

func typeID(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string {
		if p == nil {
			return ""
		}
		return p.Path()
	})
}

func typeDebugString(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string {
		if p == nil {
			return ""
		}
		return p.Path()
	})
}

func providerNameFromType(t types.Type) string {
	switch tt := t.(type) {
	case *types.Named:
		if tt.Obj() != nil {
			return tt.Obj().Name()
		}
	case *types.Pointer:
		return providerNameFromType(tt.Elem())
	}
	return "Value"
}

func sanitizeIdent(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unnamed"
	}

	var b strings.Builder
	for i, r := range s {
		ok := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '_'

		if ok {
			if i == 0 && (r >= '0' && r <= '9') {
				b.WriteRune('_')
			}
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	return b.String()
}
