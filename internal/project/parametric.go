package project

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/yuechen-li-dev/oct/internal/ast"
	"github.com/yuechen-li-dev/oct/internal/builtin"
)

// elaborateParametrics performs the deliberately bounded PARAMETRICS-M0 pass.
// Templates are authoring declarations only: every application is cloned with
// exact type substitution into an ordinary declaration in the consuming
// package. The existing typechecker, interpreter, FLOW lowering, and Go backend
// never receive an open type parameter or template declaration.
func elaborateParametrics(program Program) (Program, error) {
	started := time.Now()
	e := parametricElaborator{
		program:           &program,
		recordTemplates:   map[string]ast.RecordDecl{},
		functionTemplates: map[string]ast.FunctionDecl{},
		flowTemplates:     map[string]ast.FlowDecl{},
		instantiations:    map[string]string{},
		selectors:         map[string]string{},
	}
	if err := e.collectTemplates(); err != nil {
		return Program{}, err
	}
	if err := e.processConcreteDeclarations(); err != nil {
		return Program{}, err
	}
	if err := e.assertClosedProgram(); err != nil {
		return Program{}, err
	}
	program.Parametrics.ElaborationNanoseconds = time.Since(started).Nanoseconds()
	return program, nil
}

type parametricElaborator struct {
	program            *Program
	recordTemplates    map[string]ast.RecordDecl
	functionTemplates  map[string]ast.FunctionDecl
	flowTemplates      map[string]ast.FlowDecl
	instantiations     map[string]string
	selectors          map[string]string
	instantiationStack []string
	rewriteOriginStack []string
	rewriteShadowStack []map[string]struct{}
}

const (
	maximumSpecializationDepth   = 128
	maximumUniqueSpecializations = 4096
)

func templateKey(pkg, name string) string { return pkg + "." + name }

func (e *parametricElaborator) collectTemplates() error {
	for pkgName, pkg := range e.program.Packages {
		records := pkg.Records[:0]
		for _, decl := range pkg.Records {
			if !decl.IsTemplate {
				records = append(records, decl)
				continue
			}
			key := templateKey(pkgName, decl.Name)
			if _, exists := e.recordTemplates[key]; exists {
				return fmt.Errorf("duplicate template record '%s'", key)
			}
			e.recordTemplates[key] = decl
			e.program.Parametrics.TemplateRecords++
		}
		pkg.Records = records
		functions := pkg.Functions[:0]
		for _, decl := range pkg.Functions {
			if !decl.IsTemplate {
				functions = append(functions, decl)
				continue
			}
			key := templateKey(pkgName, decl.Name)
			if _, exists := e.functionTemplates[key]; exists {
				return fmt.Errorf("duplicate template function '%s'", key)
			}
			e.functionTemplates[key] = decl
			e.program.Parametrics.TemplateFunctions++
		}
		pkg.Functions = functions
		flows := pkg.Flows[:0]
		for _, decl := range pkg.Flows {
			if !decl.IsTemplate {
				flows = append(flows, decl)
				continue
			}
			key := templateKey(pkgName, decl.Name)
			if _, exists := e.flowTemplates[key]; exists {
				return fmt.Errorf("duplicate template flow/query '%s'", key)
			}
			e.flowTemplates[key] = decl
			e.program.Parametrics.TemplateFlows++
		}
		pkg.Flows = flows
		e.program.Packages[pkgName] = pkg
	}
	return nil
}

func (e *parametricElaborator) processConcreteDeclarations() error {
	processedRecords, processedFunctions, processedFlows := map[string]int{}, map[string]int{}, map[string]int{}
	processedLets := map[string]bool{}
	for {
		progress := false
		packageNames := make([]string, 0, len(e.program.Packages))
		for name := range e.program.Packages {
			packageNames = append(packageNames, name)
		}
		sort.Strings(packageNames)
		for _, pkgName := range packageNames {
			pkg := e.program.Packages[pkgName]
			if !processedLets[pkgName] {
				for i, binding := range pkg.Lets {
					rewritten, err := e.rewriteStmt(pkgName, binding.LetStmt, ast.TypeRef{}, nil)
					if err != nil {
						return fmt.Errorf("%s:%d:%d: package let %s: %w", binding.SourcePath, binding.Line, binding.Column, binding.Name, err)
					}
					pkg = e.program.Packages[pkgName]
					pkg.Lets[i].LetStmt = rewritten.(ast.LetStmt)
					progress = true
				}
				processedLets[pkgName] = true
			}
			for processedRecords[pkgName] < len(pkg.Records) {
				i := processedRecords[pkgName]
				decl, err := e.rewriteRecord(pkgName, pkg.Records[i], nil)
				if err != nil {
					return err
				}
				pkg = e.program.Packages[pkgName]
				pkg.Records[i] = decl
				processedRecords[pkgName]++
				progress = true
			}
			e.program.Packages[pkgName] = pkg
			pkg = e.program.Packages[pkgName]
			for processedFunctions[pkgName] < len(pkg.Functions) {
				i := processedFunctions[pkgName]
				decl, err := e.rewriteFunction(pkgName, pkg.Functions[i], nil)
				if err != nil {
					return err
				}
				pkg = e.program.Packages[pkgName]
				pkg.Functions[i] = decl
				processedFunctions[pkgName]++
				progress = true
			}
			e.program.Packages[pkgName] = pkg
			pkg = e.program.Packages[pkgName]
			for processedFlows[pkgName] < len(pkg.Flows) {
				i := processedFlows[pkgName]
				decl, err := e.rewriteFlow(pkgName, pkg.Flows[i], nil)
				if err != nil {
					return err
				}
				pkg = e.program.Packages[pkgName]
				pkg.Flows[i] = decl
				processedFlows[pkgName]++
				progress = true
			}
			e.program.Packages[pkgName] = pkg
		}
		if !progress {
			return nil
		}
	}
}

func substitution(parameters []string, arguments []ast.TypeRef, display string) (map[string]ast.TypeRef, error) {
	if len(parameters) != len(arguments) {
		return nil, fmt.Errorf("%s expects %d type arguments, got %d", display, len(parameters), len(arguments))
	}
	result := make(map[string]ast.TypeRef, len(parameters))
	for i, name := range parameters {
		result[name] = arguments[i]
	}
	return result, nil
}

func (e *parametricElaborator) rewriteRecord(pkgName string, decl ast.RecordDecl, subst map[string]ast.TypeRef) (ast.RecordDecl, error) {
	decl.Fields = append([]ast.RecordField(nil), decl.Fields...)
	for i := range decl.Fields {
		t, err := e.rewriteType(pkgName, decl.Fields[i].Type, subst)
		if err != nil {
			return ast.RecordDecl{}, fmt.Errorf("record '%s' field '%s': %w", decl.Name, decl.Fields[i].Name, err)
		}
		decl.Fields[i].Type = t
	}
	return decl, nil
}

func (e *parametricElaborator) rewriteFunction(pkgName string, decl ast.FunctionDecl, subst map[string]ast.TypeRef) (ast.FunctionDecl, error) {
	decl.Parameters = append([]ast.Parameter(nil), decl.Parameters...)
	for i := range decl.Parameters {
		t, err := e.rewriteType(pkgName, decl.Parameters[i].Type, subst)
		if err != nil {
			return ast.FunctionDecl{}, e.contextError(decl.TemplateOrigin, fmt.Sprintf("parameter %s", decl.Parameters[i].Name), err)
		}
		decl.Parameters[i].Type = t
	}
	var err error
	decl.ReturnType, err = e.rewriteType(pkgName, decl.ReturnType, subst)
	if err != nil {
		return ast.FunctionDecl{}, e.contextError(decl.TemplateOrigin, "return type", err)
	}
	if decl.IsFallible {
		decl.ErrorType, err = e.rewriteType(pkgName, decl.ErrorType, subst)
		if err != nil {
			return ast.FunctionDecl{}, err
		}
	}
	decl.Body, err = e.rewriteBlock(pkgName, decl.Body, decl.ReturnType, subst)
	if err != nil {
		return ast.FunctionDecl{}, e.contextError(decl.TemplateOrigin, "body", err)
	}
	return decl, nil
}

func (e *parametricElaborator) rewriteFlow(pkgName string, decl ast.FlowDecl, subst map[string]ast.TypeRef) (ast.FlowDecl, error) {
	var err error
	decl.Parameters = append([]ast.Parameter(nil), decl.Parameters...)
	decl.Board = append([]ast.BoardField(nil), decl.Board...)
	decl.States = append([]ast.StateDecl(nil), decl.States...)
	if decl.TurnInput != nil {
		value := *decl.TurnInput
		decl.TurnInput = &value
	}
	if decl.YieldType != nil {
		value := *decl.YieldType
		decl.YieldType = &value
	}
	for i := range decl.Parameters {
		decl.Parameters[i].Type, err = e.rewriteType(pkgName, decl.Parameters[i].Type, subst)
		if err != nil {
			return ast.FlowDecl{}, e.contextError(decl.TemplateOrigin, fmt.Sprintf("parameter %s", decl.Parameters[i].Name), err)
		}
	}
	if decl.TurnInput != nil {
		decl.TurnInput.Type, err = e.rewriteType(pkgName, decl.TurnInput.Type, subst)
		if err != nil {
			return ast.FlowDecl{}, err
		}
	}
	if decl.YieldType != nil {
		t, typeErr := e.rewriteType(pkgName, *decl.YieldType, subst)
		if typeErr != nil {
			return ast.FlowDecl{}, typeErr
		}
		decl.YieldType = &t
	}
	decl.ReturnType, err = e.rewriteType(pkgName, decl.ReturnType, subst)
	if err != nil {
		return ast.FlowDecl{}, err
	}
	for i := range decl.Board {
		decl.Board[i].Type, err = e.rewriteType(pkgName, decl.Board[i].Type, subst)
		if err != nil {
			return ast.FlowDecl{}, err
		}
	}
	for i := range decl.States {
		decl.States[i].Body, err = e.rewriteBlock(pkgName, decl.States[i].Body, decl.ReturnType, subst)
		if err != nil {
			return ast.FlowDecl{}, e.contextError(decl.TemplateOrigin, "FLOW/query body", err)
		}
	}
	return decl, nil
}

func (e *parametricElaborator) rewriteType(pkgName string, t ast.TypeRef, subst map[string]ast.TypeRef) (ast.TypeRef, error) {
	if t.FlowInstanceOf != nil {
		result, err := e.rewriteType(pkgName, *t.FlowInstanceOf, subst)
		if err != nil {
			return ast.TypeRef{}, err
		}
		t.FlowInstanceOf = &result
		return t, nil
	}
	if subst != nil && t.Package == "" && len(t.TypeArguments) == 0 && t.Function == nil && t.VectorOf == nil && t.MatrixOf == nil {
		if replacement, ok := subst[t.Name]; ok {
			depth := t.ArrayDepth
			if t.IsArray && depth == 0 {
				depth = 1
			}
			replacement.ArrayDepth += depth
			replacement.IsArray = replacement.ArrayDepth > 0
			return replacement, nil
		}
	}
	t.TypeArguments = append([]ast.TypeRef(nil), t.TypeArguments...)
	for i := range t.TypeArguments {
		var err error
		t.TypeArguments[i], err = e.rewriteType(pkgName, t.TypeArguments[i], subst)
		if err != nil {
			return ast.TypeRef{}, err
		}
	}
	if t.VectorOf != nil {
		v, err := e.rewriteType(pkgName, *t.VectorOf, subst)
		if err != nil {
			return ast.TypeRef{}, err
		}
		t.VectorOf = &v
	}
	if t.MatrixOf != nil {
		v, err := e.rewriteType(pkgName, *t.MatrixOf, subst)
		if err != nil {
			return ast.TypeRef{}, err
		}
		t.MatrixOf = &v
	}
	if t.Function != nil {
		f := *t.Function
		f.Parameters = append([]ast.TypeRef(nil), f.Parameters...)
		for i := range f.Parameters {
			v, err := e.rewriteType(pkgName, f.Parameters[i], subst)
			if err != nil {
				return ast.TypeRef{}, err
			}
			f.Parameters[i] = v
		}
		v, err := e.rewriteType(pkgName, f.ReturnType, subst)
		if err != nil {
			return ast.TypeRef{}, err
		}
		f.ReturnType = v
		if f.ErrorType != nil {
			v, err := e.rewriteType(pkgName, *f.ErrorType, subst)
			if err != nil {
				return ast.TypeRef{}, err
			}
			f.ErrorType = &v
		}
		t.Function = &f
	}
	if t.Name == "Selector" && t.Package == "" {
		if len(t.TypeArguments) != 2 {
			return ast.TypeRef{}, fmt.Errorf("Selector expects 2 type arguments, got %d", len(t.TypeArguments))
		}
		owner, result := t.TypeArguments[0], t.TypeArguments[1]
		if owner.IsArray || owner.Function != nil || owner.VectorOf != nil || owner.MatrixOf != nil {
			return ast.TypeRef{}, fmt.Errorf("Selector owner must be a nominal record type, got %s", displayType(owner))
		}
		return ast.TypeRef{Function: &ast.FunctionTypeRef{Parameters: []ast.TypeRef{owner}, ReturnType: result}, SelectorOwner: &owner, SelectorResult: &result}, nil
	}
	if t.Package == "" && t.Name == "UI" && len(t.TypeArguments) > 0 {
		// `UI<M>` is the builtin view type over a message enum, checked by
		// the typechecker; like Option it is not a template.
		return t, nil
	}
	if t.Package == "" && t.Name == ast.OptionTypeName && len(t.TypeArguments) > 0 {
		// `Option<T>` is a builtin enum, not a template: it is one type for
		// the whole program, so it is not copied into the package that
		// names it. Its argument has been rewritten above, and the
		// typechecker checks that there is one.
		return t, nil
	}
	if len(t.TypeArguments) > 0 {
		originPkg := t.Package
		if originPkg == "" {
			originPkg = pkgName
		}
		if _, ok := e.recordTemplates[templateKey(originPkg, t.Name)]; !ok {
			return ast.TypeRef{}, fmt.Errorf("%s is not a template record", displayType(t))
		}
		name, err := e.instantiateRecord(pkgName, originPkg, t.Name, t.TypeArguments)
		if err != nil {
			return ast.TypeRef{}, err
		}
		t.Package, t.Name, t.TypeArguments = "", name, nil
	}
	return t, nil
}

func (e *parametricElaborator) instantiateRecord(consumerPkg, originPkg, name string, args []ast.TypeRef) (string, error) {
	decl := e.recordTemplates[templateKey(originPkg, name)]
	return e.instantiate(consumerPkg, originPkg, "record", name, decl.TypeParameters, args, func(concrete string, subst map[string]ast.TypeRef, origin *ast.TemplateOrigin) error {
		e.program.Parametrics.RecordInstantiations++
		clone := decl
		clone.Name, clone.TypeParameters, clone.IsTemplate, clone.TemplateOrigin = concrete, nil, false, origin
		if originPkg != consumerPkg {
			for i := range clone.Fields {
				clone.Fields[i].Type = e.qualifyOriginType(originPkg, clone.Fields[i].Type, subst)
			}
		}
		var err error
		clone, err = e.rewriteRecord(consumerPkg, clone, subst)
		if err != nil {
			return err
		}
		pkg := e.program.Packages[consumerPkg]
		pkg.Records = append(pkg.Records, clone)
		e.program.Packages[consumerPkg] = pkg
		return nil
	})
}

func (e *parametricElaborator) instantiateFunction(consumerPkg, originPkg, name string, args []ast.TypeRef) (string, error) {
	decl := e.functionTemplates[templateKey(originPkg, name)]
	return e.instantiate(consumerPkg, originPkg, "function", name, decl.TypeParameters, args, func(concrete string, subst map[string]ast.TypeRef, origin *ast.TemplateOrigin) error {
		e.program.Parametrics.FunctionInstantiations++
		clone := decl
		clone.Name, clone.TypeParameters, clone.IsTemplate, clone.TemplateOrigin = concrete, nil, false, origin
		if originPkg != consumerPkg {
			for i := range clone.Parameters {
				clone.Parameters[i].Type = e.qualifyOriginType(originPkg, clone.Parameters[i].Type, subst)
			}
			clone.ReturnType = e.qualifyOriginType(originPkg, clone.ReturnType, subst)
			if clone.IsFallible {
				clone.ErrorType = e.qualifyOriginType(originPkg, clone.ErrorType, subst)
			}
		}
		var err error
		if originPkg != consumerPkg {
			e.rewriteOriginStack = append(e.rewriteOriginStack, originPkg)
			shadows := make(map[string]struct{}, len(clone.Parameters))
			for _, parameter := range clone.Parameters {
				shadows[parameter.Name] = struct{}{}
			}
			e.rewriteShadowStack = append(e.rewriteShadowStack, shadows)
			defer func() {
				e.rewriteOriginStack = e.rewriteOriginStack[:len(e.rewriteOriginStack)-1]
				e.rewriteShadowStack = e.rewriteShadowStack[:len(e.rewriteShadowStack)-1]
			}()
		}
		clone, err = e.rewriteFunction(consumerPkg, clone, subst)
		if err != nil {
			return err
		}
		pkg := e.program.Packages[consumerPkg]
		pkg.Functions = append(pkg.Functions, clone)
		e.program.Packages[consumerPkg] = pkg
		return nil
	})
}

// qualifyOriginType preserves the declaration identity of unqualified sibling
// types when a template is cloned into a consumer package. Type parameters
// remain consumer-owned; only exact declarations from the origin package are
// qualified.
func (e *parametricElaborator) qualifyOriginType(originPkg string, t ast.TypeRef, subst map[string]ast.TypeRef) ast.TypeRef {
	t.TypeArguments = append([]ast.TypeRef(nil), t.TypeArguments...)
	for i := range t.TypeArguments {
		t.TypeArguments[i] = e.qualifyOriginType(originPkg, t.TypeArguments[i], subst)
	}
	if t.Function != nil {
		functionType := *t.Function
		functionType.Parameters = append([]ast.TypeRef(nil), functionType.Parameters...)
		for i := range functionType.Parameters {
			functionType.Parameters[i] = e.qualifyOriginType(originPkg, functionType.Parameters[i], subst)
		}
		functionType.ReturnType = e.qualifyOriginType(originPkg, functionType.ReturnType, subst)
		if functionType.ErrorType != nil {
			errorType := e.qualifyOriginType(originPkg, *functionType.ErrorType, subst)
			functionType.ErrorType = &errorType
		}
		t.Function = &functionType
	}
	if t.VectorOf != nil {
		value := e.qualifyOriginType(originPkg, *t.VectorOf, subst)
		t.VectorOf = &value
	}
	if t.MatrixOf != nil {
		value := e.qualifyOriginType(originPkg, *t.MatrixOf, subst)
		t.MatrixOf = &value
	}
	if t.Package == "" {
		if _, isTypeParameter := subst[t.Name]; !isTypeParameter && e.originOwnsType(originPkg, t.Name) {
			t.Package = originPkg
		}
	}
	return t
}

func (e *parametricElaborator) originOwnsType(originPkg, name string) bool {
	if _, exists := e.recordTemplates[templateKey(originPkg, name)]; exists {
		return true
	}
	pkg, exists := e.program.Packages[originPkg]
	if !exists {
		return false
	}
	for _, record := range pkg.Records {
		if record.Name == name {
			return true
		}
	}
	for _, enumDecl := range pkg.Enums {
		if enumDecl.Name == name {
			return true
		}
	}
	for _, conceptDecl := range pkg.Concepts {
		if conceptDecl.Name == name {
			return true
		}
	}
	return false
}

func (e *parametricElaborator) originOwnsFunction(originPkg, name string) bool {
	if _, exists := e.functionTemplates[templateKey(originPkg, name)]; exists {
		return true
	}
	pkg, exists := e.program.Packages[originPkg]
	if !exists {
		return false
	}
	for _, function := range pkg.Functions {
		if function.Name == name {
			return true
		}
	}
	return false
}

func (e *parametricElaborator) currentRewriteOrigin() (string, bool) {
	if len(e.rewriteOriginStack) == 0 {
		return "", false
	}
	return e.rewriteOriginStack[len(e.rewriteOriginStack)-1], true
}

func (e *parametricElaborator) rewriteCallIsShadowed(name string) bool {
	if len(e.rewriteShadowStack) == 0 {
		return false
	}
	_, shadowed := e.rewriteShadowStack[len(e.rewriteShadowStack)-1][name]
	return shadowed
}

func (e *parametricElaborator) instantiateFlow(consumerPkg, originPkg, name string, args []ast.TypeRef) (string, error) {
	decl := e.flowTemplates[templateKey(originPkg, name)]
	return e.instantiate(consumerPkg, originPkg, "flow/query", name, decl.TypeParameters, args, func(concrete string, subst map[string]ast.TypeRef, origin *ast.TemplateOrigin) error {
		e.program.Parametrics.FlowInstantiations++
		clone := decl
		clone.Name, clone.TypeParameters, clone.IsTemplate, clone.TemplateOrigin = concrete, nil, false, origin
		var err error
		clone, err = e.rewriteFlow(consumerPkg, clone, subst)
		if err != nil {
			return err
		}
		pkg := e.program.Packages[consumerPkg]
		pkg.Flows = append(pkg.Flows, clone)
		e.program.Packages[consumerPkg] = pkg
		return nil
	})
}

func (e *parametricElaborator) instantiate(consumerPkg, originPkg, kind, name string, parameters []string, args []ast.TypeRef, emit func(string, map[string]ast.TypeRef, *ast.TemplateOrigin) error) (string, error) {
	display := originPkg + "." + name
	subst, err := substitution(parameters, args, display)
	if err != nil {
		return "", err
	}
	canonicalArgs := make([]string, len(args))
	for i := range args {
		canonicalArgs[i] = canonicalType(args[i])
	}
	key := consumerPkg + "|" + kind + "|" + display + "<" + strings.Join(canonicalArgs, ",") + ">"
	e.program.Parametrics.InstantiationRequests++
	if concrete, ok := e.instantiations[key]; ok {
		e.program.Parametrics.ReusedInstantiations++
		return concrete, nil
	}
	concrete := concreteName(originPkg == consumerPkg, originPkg, name, args)
	request := display + "<" + strings.Join(canonicalArgs, ", ") + ">"
	if len(e.instantiationStack) >= maximumSpecializationDepth {
		chain := append(append([]string(nil), e.instantiationStack...), request)
		return "", fmt.Errorf("template specialization depth exceeds %d; possible infinite type-growth specialization: %s", maximumSpecializationDepth, strings.Join(chain, " -> "))
	}
	if len(e.instantiations) >= maximumUniqueSpecializations {
		return "", fmt.Errorf("template specialization count exceeds defensive budget of %d while instantiating %s", maximumUniqueSpecializations, request)
	}
	e.instantiations[key] = concrete
	e.instantiationStack = append(e.instantiationStack, request)
	if depth := len(e.instantiationStack); depth > e.program.Parametrics.MaximumSpecializationDepth {
		e.program.Parametrics.MaximumSpecializationDepth = depth
	}
	defer func() { e.instantiationStack = e.instantiationStack[:len(e.instantiationStack)-1] }()
	originArgs := append([]ast.TypeRef(nil), args...)
	origin := &ast.TemplateOrigin{
		Package:            originPkg,
		Declaration:        name,
		TypeArguments:      originArgs,
		InstantiationChain: append([]string(nil), e.instantiationStack...),
	}
	if err := emit(concrete, subst, origin); err != nil {
		delete(e.instantiations, key)
		return "", fmt.Errorf("while instantiating %s<%s>: %w", display, joinDisplayTypes(args), err)
	}
	return concrete, nil
}

// assertClosedProgram enforces the early-specialization boundary before the
// ordinary typechecker, interpreter, FLOW lowerer, or backend can observe an
// authoring-time template declaration or one of its open type parameters.
func (e *parametricElaborator) assertClosedProgram() error {
	for pkgName, pkg := range e.program.Packages {
		for _, decl := range pkg.Records {
			if decl.IsTemplate || len(decl.TypeParameters) != 0 {
				return fmt.Errorf("internal compiler error: template record %s.%s reached the concrete program", pkgName, decl.Name)
			}
			if err := e.assertClosedDeclaration(pkgName, decl.TemplateOrigin, decl); err != nil {
				return err
			}
		}
		for _, decl := range pkg.Functions {
			if decl.IsTemplate || len(decl.TypeParameters) != 0 {
				return fmt.Errorf("internal compiler error: template function %s.%s reached the concrete program", pkgName, decl.Name)
			}
			if err := e.assertClosedDeclaration(pkgName, decl.TemplateOrigin, decl); err != nil {
				return err
			}
		}
		for _, decl := range pkg.Flows {
			if decl.IsTemplate || len(decl.TypeParameters) != 0 {
				return fmt.Errorf("internal compiler error: template flow/query %s.%s reached the concrete program", pkgName, decl.Name)
			}
			if err := e.assertClosedDeclaration(pkgName, decl.TemplateOrigin, decl); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *parametricElaborator) assertClosedDeclaration(pkgName string, origin *ast.TemplateOrigin, declaration any) error {
	if origin == nil {
		return nil
	}
	open := map[string]struct{}{}
	key := templateKey(origin.Package, origin.Declaration)
	if decl, ok := e.recordTemplates[key]; ok {
		for _, name := range decl.TypeParameters {
			open[name] = struct{}{}
		}
	}
	if decl, ok := e.functionTemplates[key]; ok {
		for _, name := range decl.TypeParameters {
			open[name] = struct{}{}
		}
	}
	if decl, ok := e.flowTemplates[key]; ok {
		for _, name := range decl.TypeParameters {
			open[name] = struct{}{}
		}
	}
	return e.assertClosedValue(pkgName, origin, open, reflect.ValueOf(declaration))
}

func (e *parametricElaborator) assertClosedValue(pkgName string, origin *ast.TemplateOrigin, open map[string]struct{}, value reflect.Value) error {
	if !value.IsValid() {
		return nil
	}
	if value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		return e.assertClosedValue(pkgName, origin, open, value.Elem())
	}
	if value.Type() == reflect.TypeOf(ast.TypeRef{}) {
		t := value.Interface().(ast.TypeRef)
		if t.Package == "" && len(t.TypeArguments) == 0 && t.Function == nil && t.VectorOf == nil && t.MatrixOf == nil {
			if _, unresolved := open[t.Name]; unresolved {
				return fmt.Errorf("internal compiler error: unresolved type parameter %s remained after instantiating %s.%s<%s>", t.Name, origin.Package, origin.Declaration, joinDisplayTypes(origin.TypeArguments))
			}
		}
	}
	if value.Type() == reflect.TypeOf(ast.CallExpr{}) {
		call := value.Interface().(ast.CallExpr)
		if len(call.TypeArguments) > 0 {
			calleePkg, calleeName, _ := directCallee(pkgName, call.Callee)
			key := templateKey(calleePkg, calleeName)
			if _, ok := e.functionTemplates[key]; ok {
				return fmt.Errorf("internal compiler error: template call %s<...> remained after instantiating %s.%s<%s>", calleeName, origin.Package, origin.Declaration, joinDisplayTypes(origin.TypeArguments))
			}
			if _, ok := e.flowTemplates[key]; ok {
				return fmt.Errorf("internal compiler error: template flow/query call %s<...> remained after instantiating %s.%s<%s>", calleeName, origin.Package, origin.Declaration, joinDisplayTypes(origin.TypeArguments))
			}
		}
	}
	switch value.Kind() {
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			if err := e.assertClosedValue(pkgName, origin, open, value.Field(i)); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if err := e.assertClosedValue(pkgName, origin, open, value.Index(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *parametricElaborator) rewriteBlock(pkgName string, block ast.Block, returnType ast.TypeRef, subst map[string]ast.TypeRef) (ast.Block, error) {
	block.Statements = append([]ast.Stmt(nil), block.Statements...)
	for i, statement := range block.Statements {
		rewritten, err := e.rewriteStmt(pkgName, statement, returnType, subst)
		if err != nil {
			return ast.Block{}, err
		}
		block.Statements[i] = rewritten
	}
	return block, nil
}

func (e *parametricElaborator) rewriteStmt(pkgName string, statement ast.Stmt, returnType ast.TypeRef, subst map[string]ast.TypeRef) (ast.Stmt, error) {
	var err error
	switch s := statement.(type) {
	case ast.LetStmt:
		var expected *ast.TypeRef
		if s.TypeHint != nil {
			t, typeErr := e.rewriteType(pkgName, *s.TypeHint, subst)
			if typeErr != nil {
				return nil, typeErr
			}
			s.TypeHint = &t
			expected = &t
		}
		s.Value, err = e.rewriteExpr(pkgName, s.Value, expected, subst)
		return s, err
	case ast.VarStmt:
		var expected *ast.TypeRef
		if s.TypeHint != nil {
			t, typeErr := e.rewriteType(pkgName, *s.TypeHint, subst)
			if typeErr != nil {
				return nil, typeErr
			}
			s.TypeHint = &t
			expected = &t
		}
		s.Value, err = e.rewriteExpr(pkgName, s.Value, expected, subst)
		return s, err
	case ast.AssignStmt:
		s.Value, err = e.rewriteExpr(pkgName, s.Value, nil, subst)
		return s, err
	case ast.DestructureAssignStmt:
		s.Value, err = e.rewriteExpr(pkgName, s.Value, nil, subst)
		return s, err
	case ast.IndexAssignStmt:
		for i := range s.Indices {
			s.Indices[i], err = e.rewriteExpr(pkgName, s.Indices[i], nil, subst)
			if err != nil {
				return nil, err
			}
		}
		s.Value, err = e.rewriteExpr(pkgName, s.Value, nil, subst)
		return s, err
	case ast.FieldAssignStmt:
		s.Value, err = e.rewriteExpr(pkgName, s.Value, nil, subst)
		return s, err
	case ast.FieldIndexAssignStmt:
		for i := range s.Indices {
			s.Indices[i], err = e.rewriteExpr(pkgName, s.Indices[i], nil, subst)
			if err != nil {
				return nil, err
			}
		}
		s.Value, err = e.rewriteExpr(pkgName, s.Value, nil, subst)
		return s, err
	case ast.ReturnStmt:
		s.Value, err = e.rewriteExpr(pkgName, s.Value, &returnType, subst)
		return s, err
	case ast.ExprStmt:
		s.Value, err = e.rewriteExpr(pkgName, s.Value, nil, subst)
		return s, err
	case ast.ForStmt:
		s.Range, err = e.rewriteExpr(pkgName, s.Range, nil, subst)
		if err != nil {
			return nil, err
		}
		s.DescendStep, err = e.rewriteExpr(pkgName, s.DescendStep, nil, subst)
		if err != nil {
			return nil, err
		}
		s.Body, err = e.rewriteBlock(pkgName, s.Body, returnType, subst)
		return s, err
	case ast.MatchStmt:
		s.Subject, err = e.rewriteExpr(pkgName, s.Subject, nil, subst)
		if err != nil {
			return nil, err
		}
		s.OkBody, err = e.rewriteBlock(pkgName, s.OkBody, returnType, subst)
		if err != nil {
			return nil, err
		}
		s.ErrBody, err = e.rewriteBlock(pkgName, s.ErrBody, returnType, subst)
		return s, err
	case ast.IfStmt:
		s.Condition, err = e.rewriteExpr(pkgName, s.Condition, nil, subst)
		if err != nil {
			return nil, err
		}
		s.ThenBody, err = e.rewriteBlock(pkgName, s.ThenBody, returnType, subst)
		if err != nil {
			return nil, err
		}
		if s.ElseBody != nil {
			b, blockErr := e.rewriteBlock(pkgName, *s.ElseBody, returnType, subst)
			if blockErr != nil {
				return nil, blockErr
			}
			s.ElseBody = &b
		}
		return s, nil
	case ast.WhileStmt:
		s.Condition, err = e.rewriteExpr(pkgName, s.Condition, nil, subst)
		if err != nil {
			return nil, err
		}
		s.Body, err = e.rewriteBlock(pkgName, s.Body, returnType, subst)
		return s, err
	case ast.PrometheusStmt:
		s.Body, err = e.rewriteBlock(pkgName, s.Body, returnType, subst)
		return s, err
	case ast.YieldStmt:
		s.Value, err = e.rewriteExpr(pkgName, s.Value, nil, subst)
		return s, err
	case ast.WhenStmt:
		s.Cases = append([]ast.WhenCase(nil), s.Cases...)
		for i := range s.Cases {
			s.Cases[i].Condition, err = e.rewriteExpr(pkgName, s.Cases[i].Condition, nil, subst)
			if err != nil {
				return nil, err
			}
			s.Cases[i].Action, err = e.rewriteAction(pkgName, s.Cases[i].Action, returnType, subst)
			if err != nil {
				return nil, err
			}
		}
		s.Else, err = e.rewriteAction(pkgName, s.Else, returnType, subst)
		return s, err
	default:
		return statement, nil
	}
}

func (e *parametricElaborator) rewriteAction(pkgName string, action ast.WhenAction, returnType ast.TypeRef, subst map[string]ast.TypeRef) (ast.WhenAction, error) {
	switch a := action.(type) {
	case ast.WhenReturnAction:
		value, err := e.rewriteExpr(pkgName, a.Value, &returnType, subst)
		a.Value = value
		return a, err
	case ast.WhenBlockAction:
		a.Statements = append([]ast.Stmt(nil), a.Statements...)
		for i := range a.Statements {
			statement, err := e.rewriteStmt(pkgName, a.Statements[i], returnType, subst)
			if err != nil {
				return nil, err
			}
			a.Statements[i] = statement
		}
		return a, nil
	default:
		return action, nil
	}
}

func (e *parametricElaborator) rewriteExpr(pkgName string, expr ast.Expr, expected *ast.TypeRef, subst map[string]ast.TypeRef) (ast.Expr, error) {
	if expr == nil {
		return nil, nil
	}
	var err error
	switch x := expr.(type) {
	case ast.MarkupElementExpr:
		return e.rewriteMarkupElement(pkgName, x, subst)
	case ast.SelectorExpr:
		if expected == nil || expected.SelectorOwner == nil || expected.SelectorResult == nil {
			return nil, fmt.Errorf("selector .%s requires contextual type Selector<Record, FieldType>", x.Field)
		}
		name, err := e.ensureSelector(pkgName, *expected.SelectorOwner, *expected.SelectorResult, x.Field)
		if err != nil {
			return nil, err
		}
		return ast.IdentifierExpr{Name: name}, nil
	case ast.ArrayLiteralExpr:
		x.Elements = append([]ast.Expr(nil), x.Elements...)
		for i := range x.Elements {
			x.Elements[i], err = e.rewriteExpr(pkgName, x.Elements[i], nil, subst)
			if err != nil {
				return nil, err
			}
		}
		return x, nil
	case ast.RepeatExpr:
		x.Value, err = e.rewriteExpr(pkgName, x.Value, nil, subst)
		if err != nil {
			return nil, err
		}
		if x.Count != nil {
			x.Count, err = e.rewriteExpr(pkgName, x.Count, nil, subst)
			if err != nil {
				return nil, err
			}
		}
		return x, nil
	case ast.VectorLiteralExpr:
		x.Elements = append([]ast.Expr(nil), x.Elements...)
		for i := range x.Elements {
			x.Elements[i], err = e.rewriteExpr(pkgName, x.Elements[i], nil, subst)
			if err != nil {
				return nil, err
			}
		}
		return x, nil
	case ast.MatrixLiteralExpr:
		x.Rows = append([][]ast.Expr(nil), x.Rows...)
		for i := range x.Rows {
			x.Rows[i] = append([]ast.Expr(nil), x.Rows[i]...)
			for j := range x.Rows[i] {
				x.Rows[i][j], err = e.rewriteExpr(pkgName, x.Rows[i][j], nil, subst)
				if err != nil {
					return nil, err
				}
			}
		}
		x.RowCounts = append([]ast.Expr(nil), x.RowCounts...)
		for i := range x.RowCounts {
			if x.RowCounts[i] == nil {
				continue
			}
			x.RowCounts[i], err = e.rewriteExpr(pkgName, x.RowCounts[i], nil, subst)
			if err != nil {
				return nil, err
			}
		}
		return x, nil
	case ast.CallExpr:
		x.TypeArguments = append([]ast.TypeRef(nil), x.TypeArguments...)
		x.Arguments = append([]ast.Expr(nil), x.Arguments...)
		for i := range x.TypeArguments {
			x.TypeArguments[i], err = e.rewriteType(pkgName, x.TypeArguments[i], subst)
			if err != nil {
				return nil, err
			}
		}
		calleePkg, calleeName, qualified := directCallee(pkgName, x.Callee)
		if !qualified {
			if originPkg, ok := e.currentRewriteOrigin(); ok && !e.rewriteCallIsShadowed(calleeName) && e.originOwnsFunction(originPkg, calleeName) {
				calleePkg, qualified = originPkg, true
				x.Callee = ast.FieldAccessExpr{Target: ast.IdentifierExpr{Name: originPkg}, Field: calleeName}
			}
		}
		if len(x.TypeArguments) > 0 {
			if _, ok := e.functionTemplates[templateKey(calleePkg, calleeName)]; ok {
				name, instErr := e.instantiateFunction(pkgName, calleePkg, calleeName, x.TypeArguments)
				if instErr != nil {
					return nil, instErr
				}
				x.Callee, x.TypeArguments = ast.IdentifierExpr{Name: name}, nil
				calleePkg, calleeName, qualified = pkgName, name, false
			} else if _, ok := e.flowTemplates[templateKey(calleePkg, calleeName)]; ok {
				name, instErr := e.instantiateFlow(pkgName, calleePkg, calleeName, x.TypeArguments)
				if instErr != nil {
					return nil, instErr
				}
				x.Callee, x.TypeArguments = ast.IdentifierExpr{Name: name}, nil
				calleePkg, calleeName, qualified = pkgName, name, false
			}
		}
		parameterTypes := e.callParameterTypes(calleePkg, calleeName)
		for i := range x.Arguments {
			var argExpected *ast.TypeRef
			if i < len(parameterTypes) {
				argExpected = &parameterTypes[i]
			}
			x.Arguments[i], err = e.rewriteExpr(pkgName, x.Arguments[i], argExpected, subst)
			if err != nil {
				return nil, err
			}
		}
		if qualified {
			x.Callee, err = e.rewriteExpr(pkgName, x.Callee, nil, subst)
		}
		return x, err
	case ast.FunctionExpr:
		x.Parameters = append([]ast.Parameter(nil), x.Parameters...)
		for i := range x.Parameters {
			x.Parameters[i].Type, err = e.rewriteType(pkgName, x.Parameters[i].Type, subst)
			if err != nil {
				return nil, err
			}
		}
		x.ReturnType, err = e.rewriteType(pkgName, x.ReturnType, subst)
		if err != nil {
			return nil, err
		}
		if x.ErrorType != nil {
			rewritten, rewriteErr := e.rewriteType(pkgName, *x.ErrorType, subst)
			if rewriteErr != nil {
				return nil, rewriteErr
			}
			x.ErrorType = &rewritten
		}
		x.Captures = append([]ast.CaptureBinding(nil), x.Captures...)
		for i := range x.Captures {
			x.Captures[i].Value, err = e.rewriteExpr(pkgName, x.Captures[i].Value, nil, subst)
			if err != nil {
				return nil, err
			}
		}
		x.Body, err = e.rewriteBlock(pkgName, x.Body, x.ReturnType, subst)
		return x, err
	case ast.RecordLiteralExpr:
		x.TypeArguments = append([]ast.TypeRef(nil), x.TypeArguments...)
		x.Fields = append([]ast.RecordLiteralField(nil), x.Fields...)
		if len(x.TypeArguments) > 0 {
			for i := range x.TypeArguments {
				x.TypeArguments[i], err = e.rewriteType(pkgName, x.TypeArguments[i], subst)
				if err != nil {
					return nil, err
				}
			}
			originPkg, name := splitSurfaceName(pkgName, x.TypeName)
			concrete, instErr := e.instantiateRecord(pkgName, originPkg, name, x.TypeArguments)
			if instErr != nil {
				return nil, instErr
			}
			x.TypeName, x.TypeArguments = concrete, nil
		}
		fieldTypes := e.recordFieldTypes(pkgName, x.TypeName)
		for i := range x.Fields {
			fieldExpected := fieldTypes[x.Fields[i].Name]
			x.Fields[i].Value, err = e.rewriteExpr(pkgName, x.Fields[i].Value, fieldExpected, subst)
			if err != nil {
				return nil, fmt.Errorf("record literal %s field %s: %w", x.TypeName, x.Fields[i].Name, err)
			}
		}
		return x, nil
	case ast.RecordUpdateExpr:
		x.Fields = append([]ast.RecordLiteralField(nil), x.Fields...)
		x.Source, err = e.rewriteExpr(pkgName, x.Source, nil, subst)
		if err != nil {
			return nil, err
		}
		for i := range x.Fields {
			x.Fields[i].Value, err = e.rewriteExpr(pkgName, x.Fields[i].Value, nil, subst)
			if err != nil {
				return nil, err
			}
		}
		return x, nil
	case ast.IndexExpr:
		x.Indices = append([]ast.Expr(nil), x.Indices...)
		x.Target, err = e.rewriteExpr(pkgName, x.Target, nil, subst)
		if err != nil {
			return nil, err
		}
		for i := range x.Indices {
			x.Indices[i], err = e.rewriteExpr(pkgName, x.Indices[i], nil, subst)
			if err != nil {
				return nil, err
			}
		}
		return x, nil
	case ast.FieldAccessExpr:
		x.Target, err = e.rewriteExpr(pkgName, x.Target, nil, subst)
		return x, err
	case ast.BinaryExpr:
		x.Left, err = e.rewriteExpr(pkgName, x.Left, nil, subst)
		if err != nil {
			return nil, err
		}
		x.Right, err = e.rewriteExpr(pkgName, x.Right, nil, subst)
		return x, err
	case ast.UnaryExpr:
		x.Operand, err = e.rewriteExpr(pkgName, x.Operand, nil, subst)
		return x, err
	case ast.RangeExpr:
		x.Start, err = e.rewriteExpr(pkgName, x.Start, nil, subst)
		if err != nil {
			return nil, err
		}
		x.End, err = e.rewriteExpr(pkgName, x.End, nil, subst)
		if err != nil {
			return nil, err
		}
		x.Step, err = e.rewriteExpr(pkgName, x.Step, nil, subst)
		return x, err
	case ast.ParenExpr:
		x.Inner, err = e.rewriteExpr(pkgName, x.Inner, expected, subst)
		return x, err
	case ast.PropagateExpr:
		x.Inner, err = e.rewriteExpr(pkgName, x.Inner, expected, subst)
		return x, err
	case ast.UnwrapExpr:
		x.Inner, err = e.rewriteExpr(pkgName, x.Inner, expected, subst)
		return x, err
	case ast.SwitchExpr:
		x.Cases = append([]ast.SwitchCase(nil), x.Cases...)
		x.Subject, err = e.rewriteExpr(pkgName, x.Subject, nil, subst)
		if err != nil {
			return nil, err
		}
		for i := range x.Cases {
			x.Cases[i].Match, err = e.rewriteExpr(pkgName, x.Cases[i].Match, nil, subst)
			if err != nil {
				return nil, err
			}
			x.Cases[i].Value, err = e.rewriteExpr(pkgName, x.Cases[i].Value, expected, subst)
			if err != nil {
				return nil, err
			}
		}
		x.Else, err = e.rewriteExpr(pkgName, x.Else, expected, subst)
		return x, err
	case ast.MatchExpr:
		x.Cases = append([]ast.MatchCase(nil), x.Cases...)
		x.Subject, err = e.rewriteExpr(pkgName, x.Subject, nil, subst)
		if err != nil {
			return nil, err
		}
		for i := range x.Cases {
			if x.Cases[i].Label != nil {
				x.Cases[i].Label, err = e.rewriteExpr(pkgName, x.Cases[i].Label, nil, subst)
				if err != nil {
					return nil, err
				}
			}
			x.Cases[i].Value, err = e.rewriteExpr(pkgName, x.Cases[i].Value, expected, subst)
			if err != nil {
				return nil, err
			}
		}
		return x, nil
	case ast.IfExpr:
		x.Condition, err = e.rewriteExpr(pkgName, x.Condition, nil, subst)
		if err != nil {
			return nil, err
		}
		x.ThenExpr, err = e.rewriteExpr(pkgName, x.ThenExpr, expected, subst)
		if err != nil {
			return nil, err
		}
		x.ElseExpr, err = e.rewriteExpr(pkgName, x.ElseExpr, expected, subst)
		return x, err
	case ast.UtilityWhenExpr:
		x.Cases = append([]ast.UtilityWhenCase(nil), x.Cases...)
		if x.EnumTarget != nil {
			t, typeErr := e.rewriteType(pkgName, *x.EnumTarget, subst)
			if typeErr != nil {
				return nil, typeErr
			}
			x.EnumTarget = &t
		}
		for i := range x.Cases {
			x.Cases[i].Value, err = e.rewriteExpr(pkgName, x.Cases[i].Value, expected, subst)
			if err != nil {
				return nil, err
			}
			x.Cases[i].Condition, err = e.rewriteExpr(pkgName, x.Cases[i].Condition, nil, subst)
			if err != nil {
				return nil, err
			}
			x.Cases[i].Score, err = e.rewriteExpr(pkgName, x.Cases[i].Score, nil, subst)
			if err != nil {
				return nil, err
			}
		}
		x.Else, err = e.rewriteExpr(pkgName, x.Else, expected, subst)
		return x, err
	case ast.BatchExpr:
		x.Input, err = e.rewriteExpr(pkgName, x.Input, nil, subst)
		if err != nil {
			return nil, err
		}
		x.Body, err = e.rewriteBlock(pkgName, x.Body, ast.TypeRef{Name: "Void"}, subst)
		return x, err
	default:
		return expr, nil
	}
}

func (e *parametricElaborator) rewriteMarkupElement(pkgName string, element ast.MarkupElementExpr, subst map[string]ast.TypeRef) (ast.Expr, error) {
	targetPkg, targetName := splitSurfaceName(pkgName, element.Tag)
	decl, ok := e.findMarkupFunction(targetPkg, targetName)
	if !ok {
		if lowered, handled, err := e.rewriteBuiltinMarkupElement(pkgName, targetPkg, targetName, element, subst); handled {
			return lowered, err
		}
		return nil, fmt.Errorf("unknown tag symbol %s", element.Tag)
	}
	attributes := make(map[string]ast.MarkupAttribute, len(element.Attributes))
	for _, attribute := range element.Attributes {
		matched := false
		for _, parameter := range decl.Parameters {
			if strings.EqualFold(attribute.Name, parameter.Name) {
				attributes[strings.ToLower(parameter.Name)] = attribute
				matched = true
				break
			}
		}
		if !matched {
			return nil, fmt.Errorf("%s has no parameter '%s'", element.Tag, attribute.Name)
		}
	}

	args := make([]ast.Expr, 0, len(decl.Parameters))
	bodyUsed := false
	for index, parameter := range decl.Parameters {
		if attribute, exists := attributes[strings.ToLower(parameter.Name)]; exists {
			value, err := e.rewriteExpr(pkgName, attribute.Value, &parameter.Type, subst)
			if err != nil {
				return nil, fmt.Errorf("%s parameter %s: %w", element.Tag, parameter.Name, err)
			}
			args = append(args, value)
			continue
		}
		if index != len(decl.Parameters)-1 {
			return nil, fmt.Errorf("%s is missing required parameter %s", element.Tag, parameter.Name)
		}
		body, used, err := e.lowerMarkupBody(pkgName, targetPkg, element, parameter, subst)
		if err != nil {
			return nil, err
		}
		if !used {
			return nil, fmt.Errorf("%s is missing required parameter %s", element.Tag, parameter.Name)
		}
		args = append(args, body)
		bodyUsed = true
	}
	if !bodyUsed && markupHasContent(element) {
		return nil, fmt.Errorf("%s does not accept children", element.Tag)
	}
	callee := ast.Expr(ast.IdentifierExpr{Name: targetName})
	if targetPkg != pkgName {
		callee = ast.FieldAccessExpr{Target: ast.IdentifierExpr{Name: targetPkg}, Field: targetName}
	}
	return ast.CallExpr{Callee: callee, Arguments: args, Line: element.Line, Column: element.Column}, nil
}

// rewriteBuiltinMarkupElement lowers a tag that names a compiler-owned
// builtin reached through a namespace alias, such as <UI.Button ... />. Its
// parameters come from builtin.MarkupParameters; all are attributes.
func (e *parametricElaborator) rewriteBuiltinMarkupElement(pkgName, targetPkg, targetName string, element ast.MarkupElementExpr, subst map[string]ast.TypeRef) (ast.Expr, bool, error) {
	if targetPkg == pkgName {
		return nil, false, nil
	}
	builtinName, ok := builtin.ResolveNamespacedAlias(targetPkg, targetName)
	if !ok {
		return nil, false, nil
	}
	names, ok := builtin.MarkupParameters(builtinName)
	if !ok {
		return nil, false, nil
	}
	if markupHasContent(element) {
		return nil, true, fmt.Errorf("%s does not accept children", element.Tag)
	}
	values := make(map[string]ast.Expr, len(element.Attributes))
	for _, attribute := range element.Attributes {
		matched := ""
		for _, name := range names {
			if strings.EqualFold(attribute.Name, name) {
				matched = name
			}
		}
		if matched == "" {
			return nil, true, fmt.Errorf("%s has no parameter '%s'; its parameters are %s", element.Tag, attribute.Name, strings.Join(names, ", "))
		}
		if _, dup := values[matched]; dup {
			return nil, true, fmt.Errorf("%s parameter %s is given twice", element.Tag, matched)
		}
		value, err := e.rewriteExpr(pkgName, attribute.Value, nil, subst)
		if err != nil {
			return nil, true, fmt.Errorf("%s parameter %s: %w", element.Tag, matched, err)
		}
		values[matched] = value
	}
	args := make([]ast.Expr, 0, len(names))
	for _, name := range names {
		value, ok := values[name]
		if !ok {
			return nil, true, fmt.Errorf("%s is missing required parameter %s", element.Tag, name)
		}
		args = append(args, value)
	}
	callee := ast.FieldAccessExpr{Target: ast.IdentifierExpr{Name: targetPkg}, Field: targetName}
	return ast.CallExpr{Callee: callee, Arguments: args, Line: element.Line, Column: element.Column}, true, nil
}

func (e *parametricElaborator) lowerMarkupBody(pkgName, targetPkg string, element ast.MarkupElementExpr, parameter ast.Parameter, subst map[string]ast.TypeRef) (ast.Expr, bool, error) {
	if strings.EqualFold(parameter.Name, "lines") && parameter.Type.IsArray && parameter.Type.Name == "String" {
		lines := normalizeRawMarkupLines(element.RawBody)
		values := make([]ast.Expr, len(lines))
		for i, line := range lines {
			values[i] = ast.StringLiteralExpr{Value: line}
		}
		return ast.ArrayLiteralExpr{Elements: values}, true, nil
	}
	if element.StructuredError != "" {
		return nil, false, fmt.Errorf("%s has invalid structured children: %s", element.Tag, element.StructuredError)
	}
	if parameter.Type.Name == "String" && !parameter.Type.IsArray {
		for _, child := range element.Children {
			if child.Value != nil {
				return nil, false, fmt.Errorf("%s expects textual body parameter %s; embedded or element children are not accepted", element.Tag, parameter.Name)
			}
		}
		return ast.StringLiteralExpr{Value: normalizeMarkupScalarText(element.RawBody)}, true, nil
	}
	if !parameter.Type.IsArray && parameter.Type.ArrayDepth == 0 && parameter.Type.Function == nil {
		return e.lowerMarkupSingleChild(pkgName, targetPkg, element, parameter, subst)
	}
	if !parameter.Type.IsArray || parameter.Type.ArrayDepth != 1 {
		return nil, false, nil
	}
	elementType := parameter.Type
	elementType.IsArray = false
	elementType.ArrayDepth = 0
	values, err := e.lowerMarkupChildren(pkgName, targetPkg, element, elementType, subst, displayType(elementType)+"[]")
	if err != nil {
		return nil, false, err
	}
	return ast.ArrayLiteralExpr{Elements: values}, true, nil
}

// lowerMarkupSingleChild lowers the body of an element whose final
// parameter is one T, not T[]: the body is exactly one child, which is
// that argument (an element, an `{expression}`, or text through
// MarkupTextT). `<UI.Fill Weight={1.0}><Card /></UI.Fill>` is
// `UI.Fill(1.0, Card())`.
func (e *parametricElaborator) lowerMarkupSingleChild(pkgName, targetPkg string, element ast.MarkupElementExpr, parameter ast.Parameter, subst map[string]ast.TypeRef) (ast.Expr, bool, error) {
	values, err := e.lowerMarkupChildren(pkgName, targetPkg, element, parameter.Type, subst, "a "+displayType(parameter.Type))
	if err != nil {
		return nil, false, err
	}
	switch len(values) {
	case 0:
		return nil, false, nil
	case 1:
		return values[0], true, nil
	default:
		return nil, false, fmt.Errorf("%s takes one child for parameter %s (a %s, not an array), got %d; wrap them in a container", element.Tag, parameter.Name, displayType(parameter.Type), len(values))
	}
}

// lowerMarkupChildren lowers structured children, each an argument of
// elementType.
func (e *parametricElaborator) lowerMarkupChildren(pkgName, targetPkg string, element ast.MarkupElementExpr, elementType ast.TypeRef, subst map[string]ast.TypeRef, childrenLabel string) ([]ast.Expr, error) {
	children := normalizeMarkupChildren(element.Children)
	values := make([]ast.Expr, 0, len(children))
	for _, child := range children {
		if child.Value != nil {
			value, err := e.rewriteExpr(pkgName, child.Value, &elementType, subst)
			if err != nil {
				return nil, fmt.Errorf("%s child: %w", element.Tag, err)
			}
			values = append(values, value)
			continue
		}
		if child.Text == "" {
			continue
		}
		adapterName := "MarkupText" + elementType.Name
		if _, ok := e.findMarkupFunction(targetPkg, adapterName); !ok {
			return nil, fmt.Errorf("%s expects %s children, but package %s does not declare fn %s(value: String) -> %s", element.Tag, childrenLabel, targetPkg, adapterName, displayType(elementType))
		}
		callee := ast.Expr(ast.IdentifierExpr{Name: adapterName})
		if targetPkg != pkgName {
			callee = ast.FieldAccessExpr{Target: ast.IdentifierExpr{Name: targetPkg}, Field: adapterName}
		}
		values = append(values, ast.CallExpr{Callee: callee, Arguments: []ast.Expr{ast.StringLiteralExpr{Value: child.Text}}, Line: child.Line, Column: child.Column})
	}
	return values, nil
}

func (e *parametricElaborator) findMarkupFunction(pkgName, name string) (ast.FunctionDecl, bool) {
	pkg, ok := e.program.Packages[pkgName]
	if !ok {
		return ast.FunctionDecl{}, false
	}
	for _, decl := range pkg.Functions {
		if decl.Name == name {
			return decl, true
		}
	}
	return ast.FunctionDecl{}, false
}

func markupHasContent(element ast.MarkupElementExpr) bool {
	if strings.TrimSpace(element.RawBody) != "" {
		return true
	}
	for _, child := range element.Children {
		if child.Value != nil || strings.TrimSpace(child.Text) != "" {
			return true
		}
	}
	return false
}

func normalizeMarkupScalarText(value string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(value, "\r\n", "\n")), " ")
}

func normalizeMarkupChildren(children []ast.MarkupChild) []ast.MarkupChild {
	out := make([]ast.MarkupChild, 0, len(children))
	for _, child := range children {
		if child.Value != nil {
			out = append(out, child)
			continue
		}
		fields := strings.Fields(strings.ReplaceAll(child.Text, "\r\n", "\n"))
		if len(fields) == 0 {
			continue
		}
		text := strings.Join(fields, " ")
		if len(child.Text) > 0 {
			first := child.Text[0]
			leading := first == ' ' || first == '\t' || first == '\n' || first == '\r'
			firstNonSpace := len(child.Text) - len(strings.TrimLeft(child.Text, " \t\r\n"))
			if leading && !strings.ContainsAny(child.Text[:firstNonSpace], "\r\n") {
				text = " " + text
			}
			last := child.Text[len(child.Text)-1]
			if last == ' ' || last == '\t' || last == '\n' || last == '\r' {
				text += " "
			}
		}
		child.Text = text
		out = append(out, child)
	}
	return out
}

func normalizeRawMarkupLines(value string) []string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	lines := strings.Split(value, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	indent := -1
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		count := len(line) - len(strings.TrimLeft(line, " \t"))
		if indent < 0 || count < indent {
			indent = count
		}
	}
	if indent > 0 {
		for i := range lines {
			if len(lines[i]) >= indent {
				lines[i] = lines[i][indent:]
			}
		}
	}
	return lines
}

func (e *parametricElaborator) ensureSelector(pkgName string, owner, result ast.TypeRef, field string) (string, error) {
	ownerPkg, ownerName := owner.Package, owner.Name
	if ownerPkg == "" {
		ownerPkg = pkgName
	}
	record, ok := e.findRecord(ownerPkg, ownerName)
	if !ok {
		return "", fmt.Errorf("Selector .%s owner %s is not a known nominal record", field, displayType(owner))
	}
	var fieldType *ast.TypeRef
	for _, candidate := range record.Fields {
		if candidate.Name == field {
			value := candidate.Type
			fieldType = &value
			break
		}
	}
	if fieldType == nil {
		return "", fmt.Errorf("Selector .%s does not exist on %s", field, displayType(owner))
	}
	if canonicalType(*fieldType) != canonicalType(result) {
		return "", fmt.Errorf("selector .%s on %s has type %s, but Selector<%s, %s> requires %s", field, displayType(owner), displayType(*fieldType), displayType(owner), displayType(result), displayType(result))
	}
	key := pkgName + "|" + canonicalType(owner) + "." + field + "->" + canonicalType(result)
	if name, ok := e.selectors[key]; ok {
		return name, nil
	}
	name := "__oct_selector__" + mangleType(owner) + "__" + sanitizeIdentifier(field)
	getterOwner := owner
	decl := ast.FunctionDecl{
		Name: name, SourcePath: "<selector ." + field + ">", SelectorOwner: &getterOwner, SelectorField: field,
		Parameters: []ast.Parameter{{Name: "value", Type: owner}}, ReturnType: result,
		Body: ast.Block{Statements: []ast.Stmt{ast.ReturnStmt{Value: ast.FieldAccessExpr{Target: ast.IdentifierExpr{Name: "value"}, Field: field}}}},
	}
	pkg := e.program.Packages[pkgName]
	pkg.Functions = append(pkg.Functions, decl)
	e.program.Packages[pkgName] = pkg
	e.selectors[key] = name
	e.program.Parametrics.SelectorsResolved++
	return name, nil
}

func (e *parametricElaborator) findRecord(pkgName, name string) (ast.RecordDecl, bool) {
	pkg, ok := e.program.Packages[pkgName]
	if !ok {
		return ast.RecordDecl{}, false
	}
	for _, record := range pkg.Records {
		if record.Name == name {
			return record, true
		}
	}
	return ast.RecordDecl{}, false
}

func (e *parametricElaborator) recordFieldTypes(pkgName, surface string) map[string]*ast.TypeRef {
	recordPkg, name := splitSurfaceName(pkgName, surface)
	record, ok := e.findRecord(recordPkg, name)
	if !ok {
		return nil
	}
	result := make(map[string]*ast.TypeRef, len(record.Fields))
	for _, field := range record.Fields {
		t := field.Type
		result[field.Name] = &t
	}
	return result
}

func (e *parametricElaborator) callParameterTypes(pkgName, name string) []ast.TypeRef {
	pkg, ok := e.program.Packages[pkgName]
	if !ok {
		return nil
	}
	for _, fn := range pkg.Functions {
		if fn.Name == name {
			out := make([]ast.TypeRef, len(fn.Parameters))
			for i := range fn.Parameters {
				out[i] = fn.Parameters[i].Type
			}
			return out
		}
	}
	for _, flow := range pkg.Flows {
		if flow.Name == name {
			out := make([]ast.TypeRef, len(flow.Parameters))
			for i := range flow.Parameters {
				out[i] = flow.Parameters[i].Type
			}
			return out
		}
	}
	return nil
}

func directCallee(currentPkg string, expr ast.Expr) (string, string, bool) {
	switch x := expr.(type) {
	case ast.IdentifierExpr:
		return currentPkg, x.Name, false
	case ast.FieldAccessExpr:
		if id, ok := x.Target.(ast.IdentifierExpr); ok {
			return id.Name, x.Field, true
		}
	}
	return currentPkg, "", false
}

func splitSurfaceName(currentPkg, name string) (string, string) {
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		return name[:dot], name[dot+1:]
	}
	return currentPkg, name
}

func (e *parametricElaborator) contextError(origin *ast.TemplateOrigin, part string, err error) error {
	if origin == nil {
		return fmt.Errorf("%s: %w", part, err)
	}
	return fmt.Errorf("%s<%s> %s: %w", origin.Declaration, joinDisplayTypes(origin.TypeArguments), part, err)
}

var nonIdentifier = regexp.MustCompile(`[^A-Za-z0-9_]+`)

func sanitizeIdentifier(value string) string {
	value = nonIdentifier.ReplaceAllString(value, "_")
	value = strings.Trim(value, "_")
	if value == "" {
		return "Type"
	}
	return value
}

func concreteName(local bool, originPkg, name string, args []ast.TypeRef) string {
	prefix := ""
	if !local {
		prefix = sanitizeIdentifier(originPkg) + "__"
	}
	parts := make([]string, len(args))
	for i := range args {
		parts[i] = mangleType(args[i])
	}
	candidate := prefix + name + "__" + strings.Join(parts, "__")
	if len(candidate) <= 120 {
		return candidate
	}
	hash := sha256.Sum256([]byte(candidate))
	return candidate[:96] + fmt.Sprintf("__%x", hash[:8])
}

func mangleType(t ast.TypeRef) string { return sanitizeIdentifier(canonicalType(t)) }

func canonicalType(t ast.TypeRef) string {
	if t.Function != nil {
		parts := make([]string, len(t.Function.Parameters))
		for i := range t.Function.Parameters {
			parts[i] = canonicalType(t.Function.Parameters[i])
		}
		value := "fn(" + strings.Join(parts, ",") + ")->" + canonicalType(t.Function.ReturnType)
		if t.Function.IsFallible && t.Function.ErrorType != nil {
			value += "!" + canonicalType(*t.Function.ErrorType)
		}
		return value + strings.Repeat("[]", t.ArrayDepth)
	}
	if t.VectorOf != nil {
		return "Vector<" + canonicalType(*t.VectorOf) + ">" + strings.Repeat("[]", t.ArrayDepth)
	}
	if t.MatrixOf != nil {
		return "Matrix<" + canonicalType(*t.MatrixOf) + ">" + strings.Repeat("[]", t.ArrayDepth)
	}
	name := t.Name
	if t.Package != "" {
		name = t.Package + "." + name
	}
	if len(t.TypeArguments) > 0 {
		parts := make([]string, len(t.TypeArguments))
		for i := range t.TypeArguments {
			parts[i] = canonicalType(t.TypeArguments[i])
		}
		name += "<" + strings.Join(parts, ",") + ">"
	}
	if t.HasUnit {
		name += "<" + t.Dimension.String() + ">"
	}
	depth := t.ArrayDepth
	if t.IsArray && depth == 0 {
		depth = 1
	}
	return name + strings.Repeat("[]", depth)
}

func displayType(t ast.TypeRef) string { return canonicalType(t) }
func joinDisplayTypes(types []ast.TypeRef) string {
	parts := make([]string, len(types))
	for i := range types {
		parts[i] = displayType(types[i])
	}
	return strings.Join(parts, ", ")
}
