package typecheck

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/yuechen-li-dev/oct/internal/ast"
	"github.com/yuechen-li-dev/oct/internal/builtin"
	"github.com/yuechen-li-dev/oct/internal/concept"
	"github.com/yuechen-li-dev/oct/internal/dimension"
	"github.com/yuechen-li-dev/oct/internal/project"
)

const decisionLadderIfElseDiagnostic = "nested decision-ladder `if/else` is not allowed in Oct by design. Use a condition-switch expression instead:\nlet value = switch {\n    case cond1 => value1\n    case cond2 => value2\n    else => defaultValue\n}"

var (
	uiPixelDimension  = mustDimension("px")
	uiAnchorDimension = mustDimension("ui")
	timeSecondDim     = mustDimension("s")
)

type BaseType string

const (
	BaseTypeInt     BaseType = "Int"
	BaseTypeFloat   BaseType = "Float"
	BaseTypeComplex BaseType = "Complex"
	BaseTypeBool    BaseType = "Bool"
	BaseTypeRange   BaseType = "Range"
	BaseTypeString  BaseType = "String"
	BaseTypeBytes   BaseType = "Bytes"
	BaseTypeError   BaseType = "Error"
	BaseTypeVoid    BaseType = "Void"
	BaseTypeUI      BaseType = "UI"
	BaseTypeIndex   BaseType = "Index"
)

type Type struct {
	Base              BaseType
	Name              string
	Dimension         dimension.Dimension
	Tuple             *tupleType
	IsArray           bool
	ArrayDepth        int
	IsVector          bool
	IsMatrix          bool
	IsFunction        bool
	FunctionSignature string
	IsFlowInstance    bool
	FlowIdentity      string
	FlowResultType    string
	FlowResult        *Type
	FlowInput         *Type
	FlowYield         *Type
	// UIMessage is the message type of a UI value; see ui_message.go.
	UIMessage string
}

type tupleType struct {
	Elements []Type
}

func mustDimension(name string) dimension.Dimension {
	dim, ok := dimension.FromBaseName(name)
	if !ok {
		panic(fmt.Sprintf("unknown built-in dimension %q", name))
	}
	return dim
}

func withArrayDepth(t Type, depth int) Type {
	t.ArrayDepth = depth
	t.IsArray = depth > 0
	return t
}

func peelArrayType(t Type) Type {
	if !t.IsArray || t.ArrayDepth <= 0 {
		return t
	}
	return withArrayDepth(t, t.ArrayDepth-1)
}

func (t Type) String() string {
	if t.Tuple != nil {
		parts := make([]string, 0, len(t.Tuple.Elements))
		for _, element := range t.Tuple.Elements {
			parts = append(parts, element.String())
		}
		return "(" + strings.Join(parts, ", ") + ")"
	}
	base := t.Name
	if base == "" {
		base = string(t.Base)
	}
	if t.Name == "" && isDimensionCapableBaseType(t.Base) && !t.Dimension.IsDimensionless() {
		base += "<" + t.Dimension.String() + ">"
	}
	if t.Name == "" && t.Base == BaseTypeUI && isConcreteUIMessage(t.UIMessage) {
		base += "<" + t.UIMessage + ">"
	}
	if t.IsFunction {
		return t.FunctionSignature
	}
	if t.IsFlowInstance {
		return "FlowInstance<" + t.FlowResultType + ">"
	}
	if t.IsVector {
		base = "Vector<" + base + ">"
	}
	if t.IsMatrix {
		base = "Matrix<" + base + ">"
	}
	if t.IsArray {
		return base + strings.Repeat("[]", t.ArrayDepth)
	}
	return base
}

type ExprType struct {
	ValueType Type
	Fallible  bool
	EinTerm   *einsteinTermType
}

type einsteinTermType struct {
	ScalarType Type
	Rank       int
	Labels     []string
	HasLabels  bool
}

type functionSignature struct {
	parameters []Type
	returnType Type
	isFallible bool
	isArtifact bool
}

func (s functionSignature) asType() Type {
	return Type{IsFunction: true, FunctionSignature: s.String()}
}

func (s functionSignature) String() string {
	parts := make([]string, 0, len(s.parameters))
	for _, parameter := range s.parameters {
		parts = append(parts, parameter.String())
	}
	result := "fn(" + strings.Join(parts, ", ") + ") -> " + s.returnType.String()
	if s.isFallible {
		result += " ! Error"
	}
	return result
}

type functionContext struct {
	name                    string
	sourcePath              string
	returnType              Type
	isFallible              bool
	isTestFile              bool
	isFact                  bool
	isTheory                bool
	isBenchmark             bool
	isArtifact              bool
	isMakeFile              bool
	requiresMakeAuthority   bool
	isMakePure              bool
	inFlow                  bool
	inState                 bool
	stateBase               *scope
	stateDepth              int
	states                  map[string]struct{}
	boardType               Type
	board                   map[string]Type
	yieldType               *Type
	isRefinementConstructor bool
	outerLocalScope         *scope
	// uiPolymorphic is set when the function's signature uses bare UI, so
	// a bare UI in its body is the same message variable.
	uiPolymorphic bool
}

func Check(file ast.File) error {
	expanded, err := concept.ExpandFile(file)
	if err != nil {
		return err
	}
	file = expanded
	checker := checker{
		packageName:      file.Package,
		functions:        make(map[string]functionSignature),
		wrapperFunctions: make(map[string]functionSignature),
		functionTypes:    make(map[string]functionSignature),
		records:          make(map[string]recordInfo),
		enums:            make(map[string]enumInfo),
		flows:            make(map[string]flowSignature),
		refinements:      make(map[string]refinementInfo),
		typeNames:        make(map[string]struct{}),
		options:          make(map[string]Type),
		program: project.Program{Packages: map[string]project.Package{
			file.Package: {Name: file.Package, Concepts: file.Concepts, Records: file.Records, Enums: file.Enums},
		}},
	}
	return checker.checkFile(file)
}

func CheckProgram(program project.Program) error {
	packageCheckers := make(map[string]checker, len(program.Packages))
	for name, pkg := range program.Packages {
		file := ast.File{Package: name, Imports: pkg.Imports, Concepts: pkg.Concepts, Records: pkg.Records, Enums: pkg.Enums, Functions: pkg.Functions, Flows: pkg.Flows}
		chk := checker{
			packageName:                  name,
			functions:                    make(map[string]functionSignature),
			wrapperFunctions:             make(map[string]functionSignature),
			functionTypes:                make(map[string]functionSignature),
			records:                      make(map[string]recordInfo),
			enums:                        make(map[string]enumInfo),
			flows:                        make(map[string]flowSignature),
			refinements:                  make(map[string]refinementInfo),
			typeNames:                    make(map[string]struct{}),
			options:                      make(map[string]Type),
			program:                      program,
			allowUnresolvedImportedTypes: true,
		}
		if err := chk.registerPackageDeclarations(file); err != nil {
			return err
		}
		packageCheckers[name] = chk
	}

	for name, chk := range packageCheckers {
		imports := make(map[string]packageSymbols)
		for _, imp := range program.Packages[name].Imports {
			imported, ok := packageCheckers[imp]
			if !ok {
				return fmt.Errorf("unknown package '%s'", imp)
			}
			imports[imp] = packageSymbols{
				functions:        imported.functions,
				wrapperFunctions: imported.wrapperFunctions,
				records:          imported.records,
				enums:            imported.enums,
				flows:            imported.flows,
				refinements:      imported.refinements,
				options:          imported.options,
			}
		}
		chk.importedPackages = imports
		chk.allowUnresolvedImportedTypes = false
		file := ast.File{Package: name, Imports: program.Packages[name].Imports, Concepts: program.Packages[name].Concepts, Records: program.Packages[name].Records, Enums: program.Packages[name].Enums, Functions: program.Packages[name].Functions, Flows: program.Packages[name].Flows}
		if err := chk.rebindRecordTypes(file); err != nil {
			return err
		}
		packageCheckers[name] = chk
	}

	for name, pkg := range program.Packages {
		file := ast.File{Package: name, Imports: pkg.Imports, Concepts: pkg.Concepts, Records: pkg.Records, Enums: pkg.Enums, Functions: pkg.Functions, Flows: pkg.Flows}
		chk := packageCheckers[name]
		if err := chk.registerFunctionSignatures(file); err != nil {
			return err
		}
		if err := chk.registerWrapperFunctionSignatures(pkg); err != nil {
			return err
		}
		if err := chk.validateArtifactCapabilityProviders(file); err != nil {
			return err
		}
		packageCheckers[name] = chk
	}

	resolvedLets := make(map[string]map[string]ast.Expr)
	packageNames := make([]string, 0, len(program.Packages))
	for name := range program.Packages {
		packageNames = append(packageNames, name)
	}
	slices.Sort(packageNames)
	for _, name := range packageNames {
		pkg := program.Packages[name]
		file := ast.File{Package: name, Imports: pkg.Imports, Concepts: pkg.Concepts, Records: pkg.Records, Enums: pkg.Enums, Functions: pkg.Functions, Flows: pkg.Flows}
		chk := packageCheckers[name]
		var err error
		chk.packageScope, resolvedLets[name], err = chk.checkPackageLets(pkg.Lets, pkg.Imports)
		if err != nil {
			return err
		}
		if err := chk.checkPackageFunctions(file); err != nil {
			return err
		}
	}
	for name, values := range resolvedLets {
		if len(values) > 0 {
			pkg := program.Packages[name]
			pkg.LetValues = values
			program.Packages[name] = pkg
		}
	}
	return nil
}

func (c checker) validateArtifactCapabilityProviders(file ast.File) error {
	for _, fn := range file.Functions {
		provider := fn.ArtifactCapabilityProvider
		if !fn.IsArtifact || provider == "" {
			continue
		}
		signature, ok := c.functions[provider]
		if !ok {
			return fmt.Errorf("%s: [Artifact] capability request provider %s is not a package-local function", fn.SourcePath, provider)
		}
		if len(signature.parameters) != 0 || signature.isFallible {
			return fmt.Errorf("%s: [Artifact] capability request provider %s must take no parameters and be infallible", fn.SourcePath, provider)
		}
		if signature.returnType.Name != "ArtifactCapabilityRequest" || signature.returnType.IsArray {
			return fmt.Errorf("%s: [Artifact] capability request provider %s must return the package-local ArtifactCapabilityRequest Concept", fn.SourcePath, provider)
		}
		record, ok := c.records["ArtifactCapabilityRequest"]
		if !ok || !record.isConcept {
			return fmt.Errorf("%s: [Artifact] capability request requires a package-local record Concept named ArtifactCapabilityRequest", fn.SourcePath)
		}
		native, ok := record.fields["Native"]
		if !ok || !native.IsArray || native.Name != "NativeComputeRequest" {
			return fmt.Errorf("%s: ArtifactCapabilityRequest Concept must contain Native: NativeComputeRequest[]", fn.SourcePath)
		}
		nativeRecord, ok := c.records["NativeComputeRequest"]
		if !ok || !nativeRecord.isConcept {
			return fmt.Errorf("%s: capability request requires a package-local record Concept named NativeComputeRequest", fn.SourcePath)
		}
		for _, field := range []string{"Package", "Wrapper", "Operation"} {
			typ, exists := nativeRecord.fields[field]
			if !exists || typ.Base != BaseTypeString || typ.IsArray {
				return fmt.Errorf("%s: NativeComputeRequest Concept must contain %s: String", fn.SourcePath, field)
			}
		}
	}
	return nil
}

func (c checker) rebindRecordTypes(file ast.File) error {
	for _, record := range file.Records {
		fields := make(map[string]Type, len(record.Fields))
		rowFields := make(map[string]Type, len(record.Fields))
		fieldOrder := make([]string, 0, len(record.Fields))
		for _, field := range record.Fields {
			fieldType, err := c.resolveNonReturnType(field.Type)
			if err != nil {
				return fmt.Errorf("record '%s' field '%s': %w", record.Name, field.Name, err)
			}
			fieldType = bareUIAsNone(fieldType)
			rowFields[field.Name] = fieldType
			if record.IsTable {
				fieldType = tableColumnType(fieldType)
			}
			fields[field.Name] = fieldType
			fieldOrder = append(fieldOrder, field.Name)
		}
		rowType := "__oct_table_row_" + record.Name
		c.records[record.Name] = recordInfo{fields: fields, fieldOrder: fieldOrder, isTable: record.IsTable, isConcept: record.IsConcept, rowType: rowType}
		if record.IsTable {
			c.records[rowType] = recordInfo{fields: rowFields, fieldOrder: fieldOrder}
		}
	}
	for _, record := range file.Records {
		if !record.IsTable {
			continue
		}
		for _, field := range record.Fields {
			cellType, err := c.resolveNonReturnType(field.Type)
			if err != nil {
				return err
			}
			if nested, ok := c.lookupRecord(cellType.Name); ok && nested.isTable && !cellType.IsArray {
				return fmt.Errorf("[OCT-RTBL006] record table '%s' column '%s' cannot use record table '%s' as a cell type", record.Name, field.Name, cellType.Name)
			}
		}
	}
	return nil
}

type checker struct {
	// packageName is the package whose declarations and bodies this checker
	// checks.
	packageName      string
	functions        map[string]functionSignature
	wrapperFunctions map[string]functionSignature
	functionTypes    map[string]functionSignature
	records          map[string]recordInfo
	enums            map[string]enumInfo
	flows            map[string]flowSignature
	refinements      map[string]refinementInfo
	typeNames        map[string]struct{}
	options          map[string]Type // every option type this checker has formed, by name; see option.go
	packageScope     *scope
	// program is every package of the program, imported by the checked
	// package or not. Only the check of a Json call uses it: the type it
	// reads is followed into every package it reaches.
	program                      project.Program
	importedPackages             map[string]packageSymbols
	allowUnresolvedImportedTypes bool
}

type packageSymbols struct {
	functions        map[string]functionSignature
	wrapperFunctions map[string]functionSignature
	records          map[string]recordInfo
	enums            map[string]enumInfo
	flows            map[string]flowSignature
	refinements      map[string]refinementInfo
	options          map[string]Type
}

type recordInfo struct {
	fields     map[string]Type
	fieldOrder []string
	isTable    bool
	isConcept  bool
	rowType    string
}

func tableColumnType(cell Type) Type {
	return withArrayDepth(cell, cell.ArrayDepth+1)
}

type enumInfo struct {
	variants map[string]enumVariantInfo
}

type enumVariantInfo struct {
	payload *Type
}

type refinementInfo struct {
	name         string
	base         Type
	requirements []ast.RefinementRequirement
}

type flowSignature struct {
	parameters []Type
	returnType Type
	inputType  *Type
	yieldType  *Type
	boardType  *Type
}

type scope struct {
	parent    *scope
	values    map[string]binding
	constants map[string]constantValue
	expired   map[string]bool
}

type binding struct {
	valueType Type
	mutable   bool
	captured  bool
}

func newScope(parent *scope) *scope {
	return &scope{parent: parent, values: make(map[string]binding), constants: make(map[string]constantValue)}
}

func (s *scope) defineConstant(name string, value constantValue) { s.constants[name] = value }

func (s *scope) lookupConstant(name string) (constantValue, bool) {
	for current := s; current != nil; current = current.parent {
		value, ok := current.constants[name]
		if ok {
			return value, true
		}
		if _, bound := current.values[name]; bound {
			return constantValue{}, false
		}
		if current.expired[name] {
			return constantValue{}, false
		}
	}
	return constantValue{}, false
}

func (s *scope) define(name string, valueType Type, mutable bool) {
	delete(s.constants, name)
	s.values[name] = binding{valueType: valueType, mutable: mutable}
}

func (s *scope) defineCapture(name string, valueType Type) {
	s.values[name] = binding{valueType: valueType, captured: true}
}

func (s *scope) lookup(name string) (binding, bool) {
	for current := s; current != nil; current = current.parent {
		value, ok := current.values[name]
		if ok {
			return value, true
		}
		if current.expired[name] {
			return binding{}, false
		}
	}
	return binding{}, false
}

func (c checker) checkFile(file ast.File) error {
	if err := c.registerPackageDeclarations(file); err != nil {
		return err
	}
	if err := c.rebindRecordTypes(file); err != nil {
		return err
	}
	if err := c.registerFunctionSignatures(file); err != nil {
		return err
	}
	var err error
	c.packageScope, _, err = c.checkPackageLets(file.Lets, file.Imports)
	if err != nil {
		return err
	}
	return c.checkPackageFunctions(file)
}

func (c checker) registerPackageDeclarations(file ast.File) error {
	for _, builtinTypeName := range []string{string(BaseTypeInt), string(BaseTypeFloat), string(BaseTypeComplex), string(BaseTypeBool), string(BaseTypeString), string(BaseTypeBytes), string(BaseTypeError), string(BaseTypeVoid), string(BaseTypeUI), string(BaseTypeIndex), string(BaseTypeRange)} {
		c.typeNames[builtinTypeName] = struct{}{}
	}
	for _, conceptDecl := range file.Concepts {
		if len(conceptDecl.Requirements) == 0 {
			continue
		}
		if _, exists := c.typeNames[conceptDecl.Name]; exists {
			return fmt.Errorf("duplicate refined concept '%s'", conceptDecl.Name)
		}
		c.typeNames[conceptDecl.Name] = struct{}{}
	}
	refinedDecls := make(map[string]ast.ConceptDecl)
	for _, conceptDecl := range file.Concepts {
		if len(conceptDecl.Requirements) > 0 {
			refinedDecls[conceptDecl.Name] = conceptDecl
		}
	}
	visitingRefinement, visitedRefinement := map[string]bool{}, map[string]bool{}
	var visitRefinement func(string) error
	visitRefinement = func(name string) error {
		if visitingRefinement[name] {
			return fmt.Errorf("cyclic refinement involving '%s'", name)
		}
		if visitedRefinement[name] {
			return nil
		}
		visitingRefinement[name] = true
		decl := refinedDecls[name]
		if decl.Target.Package == "" {
			if _, ok := refinedDecls[decl.Target.Name]; ok {
				if err := visitRefinement(decl.Target.Name); err != nil {
					return err
				}
			}
		}
		visitingRefinement[name] = false
		visitedRefinement[name] = true
		return nil
	}
	for name := range refinedDecls {
		if err := visitRefinement(name); err != nil {
			return err
		}
	}
	for _, record := range file.Records {
		if _, exists := c.typeNames[record.Name]; exists {
			return fmt.Errorf("duplicate type: %s", record.Name)
		}
		c.typeNames[record.Name] = struct{}{}
	}
	for _, enumDecl := range file.Enums {
		if _, exists := c.typeNames[enumDecl.Name]; exists {
			return fmt.Errorf("duplicate type: %s", enumDecl.Name)
		}
		c.typeNames[enumDecl.Name] = struct{}{}
	}
	for _, conceptDecl := range file.Concepts {
		if len(conceptDecl.Requirements) == 0 {
			continue
		}
		base, err := c.resolveType(conceptDecl.Target, false)
		if err != nil {
			return fmt.Errorf("refined concept '%s' has unknown refinement base: %w", conceptDecl.Name, err)
		}
		if base.Name != "" || base.Tuple != nil || base.IsFunction || base.IsFlowInstance || base.IsVector || base.IsMatrix || base.Base == BaseTypeVoid || base.Base == BaseTypeError || base.Base == BaseTypeRange || base.Base == BaseTypeUI || base.Base == BaseTypeIndex || base.Base == BaseTypeBytes {
			return fmt.Errorf("refined concept '%s' has invalid refinement base shape %s; M1 supports scalar Int, Float, Bool, String, and arrays of those representations", conceptDecl.Name, base)
		}
		c.refinements[conceptDecl.Name] = refinementInfo{name: conceptDecl.Name, base: base, requirements: conceptDecl.Requirements}
		requirementScope := newScope(nil)
		requirementScope.define("Self", base, false)
		for index, requirement := range conceptDecl.Requirements {
			if err := validateRefinementExpr(requirement.Condition); err != nil {
				return fmt.Errorf("refined concept '%s' requirement %d: %w", conceptDecl.Name, index+1, err)
			}
			t, err := c.checkExpr(requirementScope, requirement.Condition, functionContext{name: "refined concept " + conceptDecl.Name})
			if err != nil {
				return fmt.Errorf("refined concept '%s' requirement %d: %w", conceptDecl.Name, index+1, err)
			}
			if t.Fallible || t.ValueType != (Type{Base: BaseTypeBool}) {
				return fmt.Errorf("refined concept '%s' requirement %d must be Bool, got %s", conceptDecl.Name, index+1, t.ValueType)
			}
		}
	}

	for _, record := range file.Records {
		if err := c.registerRecord(record); err != nil {
			if record.TemplateOrigin != nil {
				return fmt.Errorf("%s: %w", templateInstantiationContext(record.TemplateOrigin, ""), err)
			}
			return err
		}
	}
	for _, enumDecl := range file.Enums {
		if err := c.registerEnum(enumDecl); err != nil {
			return err
		}
	}

	for _, function := range file.Functions {
		// No builtin may be declared: a reserved name in any package, or the
		// unqualified name of a Random, Entropy or Json builtin inside its
		// own package.
		_, ownsRandom := builtin.LookupRandomIn(file.Package, function.Name)
		_, ownsJson := builtin.LookupJsonIn(file.Package, function.Name)
		if builtin.IsName(function.Name) || ownsRandom || ownsJson {
			return fmt.Errorf("function %s: cannot redeclare built-in function", function.Name)
		}
		if _, exists := c.functions[function.Name]; exists {
			return fmt.Errorf("duplicate function: %s", function.Name)
		}
		c.functions[function.Name] = functionSignature{}
	}
	for _, flow := range file.Flows {
		if builtin.IsName(flow.Name) {
			return fmt.Errorf("flow %s: cannot redeclare built-in function", flow.Name)
		}
		if _, exists := c.functions[flow.Name]; exists {
			return fmt.Errorf("duplicate flow: %s", flow.Name)
		}
		c.functions[flow.Name] = functionSignature{}
		c.flows[flow.Name] = flowSignature{}
	}

	return nil
}

func validateRefinementExpr(expr ast.Expr) error {
	switch node := expr.(type) {
	case ast.IntegerLiteral, ast.FloatLiteral, ast.BoolLiteral, ast.StringLiteralExpr:
		return nil
	case ast.IdentifierExpr:
		if node.Name != "Self" {
			return fmt.Errorf("unknown or illegal refinement name '%s'; only Self is available", node.Name)
		}
		return nil
	case ast.ParenExpr:
		return validateRefinementExpr(node.Inner)
	case ast.UnaryExpr:
		if node.Operator != "not" && node.Operator != "-" {
			return fmt.Errorf("impure or unsupported refinement unary operator %q", node.Operator)
		}
		return validateRefinementExpr(node.Operand)
	case ast.BinaryExpr:
		if !slices.Contains([]string{"+", "-", "*", "/", "%", "==", "!=", "<", "<=", ">", ">=", "and", "or"}, node.Operator) {
			return fmt.Errorf("impure or unsupported refinement operator %q", node.Operator)
		}
		if err := validateRefinementExpr(node.Left); err != nil {
			return err
		}
		return validateRefinementExpr(node.Right)
	case ast.CallExpr:
		callee, ok := flattenDirectCallName(node.Callee)
		if !ok || callee != "Len" || len(node.Arguments) != 1 {
			return fmt.Errorf("impure or unsupported refinement call; only Len(Self) is allowed")
		}
		return validateRefinementExpr(node.Arguments[0])
	default:
		return fmt.Errorf("impure or unsupported refinement expression %T", expr)
	}
}

func (c checker) registerFunctionSignatures(file ast.File) error {
	for _, function := range file.Functions {
		signature, err := c.resolveFunctionSignature(function)
		if err != nil {
			return fmt.Errorf("function %s: %w", function.Name, err)
		}
		c.functions[function.Name] = signature
	}
	for _, flow := range file.Flows {
		signature, err := c.resolveFlowSignature(flow)
		if err != nil {
			if strings.HasPrefix(err.Error(), "board field ") {
				return fmt.Errorf("flow %s %w", flow.Name, err)
			}
			return fmt.Errorf("flow %s: %w", flow.Name, err)
		}
		c.flows[flow.Name] = signature
	}
	return nil
}

func (c checker) checkPackageFunctions(file ast.File) error {
	for _, function := range file.Functions {
		if err := c.checkFunction(function); err != nil {
			if function.TemplateOrigin != nil {
				return fmt.Errorf("%s: %w", templateInstantiationContext(function.TemplateOrigin, function.SourcePath), err)
			}
			return err
		}
	}
	for _, flow := range file.Flows {
		if err := c.checkFlow(flow); err != nil {
			if flow.TemplateOrigin != nil {
				return fmt.Errorf("%s: %w", templateInstantiationContext(flow.TemplateOrigin, ""), err)
			}
			return err
		}
	}
	return nil
}

func templateInstantiationContext(origin *ast.TemplateOrigin, sourcePath string) string {
	chain := strings.Join(origin.InstantiationChain, " -> ")
	if chain == "" {
		chain = origin.Package + "." + origin.Declaration
	}
	context := "instantiating " + chain
	if sourcePath != "" {
		context += " from " + sourcePath
	}
	return context
}

func (c checker) registerRecord(record ast.RecordDecl) error {
	if record.IsTable && len(record.Fields) == 0 {
		return fmt.Errorf("[OCT-RTBL001] record table '%s' must declare at least one column", record.Name)
	}
	fields := make(map[string]Type, len(record.Fields))
	rowFields := make(map[string]Type, len(record.Fields))
	fieldOrder := make([]string, 0, len(record.Fields))
	for _, field := range record.Fields {
		if _, exists := fields[field.Name]; exists {
			if record.IsTable {
				return fmt.Errorf("[OCT-RTBL007] record table '%s' column '%s' specified more than once", record.Name, field.Name)
			}
			return fmt.Errorf("record '%s' field '%s' specified more than once", record.Name, field.Name)
		}
		fieldType, err := c.resolveNonReturnType(field.Type)
		if err != nil {
			return fmt.Errorf("record '%s' field '%s': %w", record.Name, field.Name, err)
		}
		fieldType = bareUIAsNone(fieldType)
		rowFields[field.Name] = fieldType
		if record.IsTable {
			fieldType = tableColumnType(fieldType)
		}
		fields[field.Name] = fieldType
		fieldOrder = append(fieldOrder, field.Name)
	}
	rowType := "__oct_table_row_" + record.Name
	c.records[record.Name] = recordInfo{fields: fields, fieldOrder: fieldOrder, isTable: record.IsTable, isConcept: record.IsConcept, rowType: rowType}
	if record.IsTable {
		c.records[rowType] = recordInfo{fields: rowFields, fieldOrder: fieldOrder}
		c.typeNames[rowType] = struct{}{}
	}
	return nil
}

func (c checker) registerEnum(enumDecl ast.EnumDecl) error {
	if len(enumDecl.Variants) == 0 {
		return fmt.Errorf("enum '%s' must declare at least one variant", enumDecl.Name)
	}

	variants := make(map[string]enumVariantInfo, len(enumDecl.Variants))
	for _, variant := range enumDecl.Variants {
		if _, exists := variants[variant.Name]; exists {
			return fmt.Errorf("enum '%s' variant '%s' specified more than once", enumDecl.Name, variant.Name)
		}
		var payloadType *Type
		if variant.Payload != nil {
			resolved, err := c.resolveNonReturnType(*variant.Payload)
			if err != nil {
				return fmt.Errorf("enum '%s' variant '%s': %w", enumDecl.Name, variant.Name, err)
			}
			resolved = bareUIAsNone(resolved)
			payloadType = &resolved
		}
		variants[variant.Name] = enumVariantInfo{payload: payloadType}
	}
	c.enums[enumDecl.Name] = enumInfo{variants: variants}
	return nil
}

func (c checker) resolveFunctionSignature(function ast.FunctionDecl) (functionSignature, error) {
	returnType, err := c.resolveReturnType(function.ReturnType)
	if err != nil {
		return functionSignature{}, err
	}
	if function.IsFallible {
		if function.ErrorType.IsArray || function.ErrorType.Name != string(BaseTypeError) || function.ErrorType.HasUnit {
			return functionSignature{}, fmt.Errorf("only built-in Error is allowed in fallible signatures")
		}
	}

	parameters := make([]Type, 0, len(function.Parameters))
	for _, parameter := range function.Parameters {
		parameterType, err := c.resolveNonReturnType(parameter.Type)
		if err != nil {
			return functionSignature{}, fmt.Errorf("parameter %s: %w", parameter.Name, err)
		}
		parameters = append(parameters, parameterType)
	}

	return functionSignature{parameters: parameters, returnType: returnType, isFallible: function.IsFallible, isArtifact: function.IsArtifact}, nil
}

func (c checker) resolveFlowSignature(flow ast.FlowDecl) (flowSignature, error) {
	returnType, err := c.resolveReturnType(flow.ReturnType)
	if err != nil {
		return flowSignature{}, err
	}
	parameters := make([]Type, 0, len(flow.Parameters))
	for _, parameter := range flow.Parameters {
		parameterType, err := c.resolveNonReturnType(parameter.Type)
		if err != nil {
			return flowSignature{}, fmt.Errorf("parameter %s: %w", parameter.Name, err)
		}
		parameters = append(parameters, parameterType)
	}
	var inputType *Type
	if flow.TurnInput != nil {
		resolved, err := c.resolveNonReturnType(flow.TurnInput.Type)
		if err != nil {
			return flowSignature{}, fmt.Errorf("turn input %s: %w", flow.TurnInput.Name, err)
		}
		inputType = &resolved
	}
	var yieldType *Type
	if flow.YieldType != nil {
		resolved, err := c.resolveNonReturnType(*flow.YieldType)
		if err != nil {
			return flowSignature{}, fmt.Errorf("yield type: %w", err)
		}
		yieldType = &resolved
	}
	var boardType *Type
	if len(flow.Board) > 0 {
		snapshot := Type{Name: flow.Name + "BoardSnapshot"}
		fields := make(map[string]Type, len(flow.Board))
		fieldOrder := make([]string, 0, len(flow.Board))
		for _, field := range flow.Board {
			fieldType, err := c.resolveFlowBoardFieldType(field)
			if err != nil {
				return flowSignature{}, fmt.Errorf("board field %s: %w", field.Name, err)
			}
			fields[field.Name] = fieldType
			fieldOrder = append(fieldOrder, field.Name)
		}
		c.records[snapshot.Name] = recordInfo{fields: fields, fieldOrder: fieldOrder}
		c.typeNames[snapshot.Name] = struct{}{}
		boardType = &snapshot
	}
	return flowSignature{parameters: parameters, returnType: returnType, inputType: inputType, yieldType: yieldType, boardType: boardType}, nil
}

func (c checker) checkFunction(function ast.FunctionDecl) error {
	if function.IsGoImport {
		return nil
	}
	signature := c.functions[function.Name]
	if function.IsTheory {
		for rowIndex, row := range function.InlineData {
			if len(row.Values) != len(signature.parameters) {
				return fmt.Errorf("function %s: [InlineData] row %d argument count mismatch: expected %d, got %d", function.Name, rowIndex, len(signature.parameters), len(row.Values))
			}
			for argIndex, value := range row.Values {
				inlineType, err := c.checkInlineDataExpr(value)
				if err != nil {
					return fmt.Errorf("function %s: [InlineData] row %d argument %d: %w", function.Name, rowIndex, argIndex, err)
				}
				if inlineType != signature.parameters[argIndex] {
					return fmt.Errorf("function %s: [InlineData] row %d argument %d expects %s, got %s", function.Name, rowIndex, argIndex, signature.parameters[argIndex], inlineType)
				}
			}
		}
	}
	functionScope := newScope(c.packageScope)
	for i, parameter := range function.Parameters {
		functionScope.define(parameter.Name, signature.parameters[i], false)
	}
	if function.CycleTime != nil {
		cycleType, err := c.checkExpr(functionScope, function.CycleTime, functionContext{})
		if err != nil {
			return fmt.Errorf("function %s: [CycleTime] argument: %w", function.Name, err)
		}
		if cycleType.ValueType.Base != BaseTypeFloat || cycleType.ValueType.IsArray || cycleType.ValueType.IsVector || cycleType.ValueType.IsMatrix || cycleType.ValueType.Dimension != timeSecondDim {
			return fmt.Errorf("function %s: [CycleTime] expects a time quantity of type Float<s>, got %s", function.Name, cycleType.ValueType)
		}
		if literal, ok := function.CycleTime.(ast.FloatLiteral); ok {
			value, parseErr := strconv.ParseFloat(literal.Value, 64)
			if parseErr == nil && value <= 0 {
				return fmt.Errorf("function %s: [CycleTime] must be > 0<s>", function.Name)
			}
		}
	}

	ctx := functionContext{name: function.Name, sourcePath: function.SourcePath, returnType: signature.returnType, isFallible: signature.isFallible, isTestFile: function.IsTestFile, isFact: function.IsFact, isTheory: function.IsTheory, isBenchmark: function.IsBenchmark, isArtifact: function.IsArtifact, isMakeFile: function.IsMakeFile, requiresMakeAuthority: function.RequiresMakeAuthority, isMakePure: function.IsMakePure, isRefinementConstructor: function.IsRefinementConstructor, uiPolymorphic: c.isUIPolymorphic(signature)}
	hasReturn, err := c.checkBlock(functionScope, function.Body, ctx)
	if err != nil {
		return err
	}
	if signature.returnType.Base == BaseTypeVoid {
		return nil
	}
	if !hasReturn {
		return fmt.Errorf("function %s: missing return statement", function.Name)
	}

	return nil
}

func (c checker) checkFlow(flow ast.FlowDecl) error {
	signature := c.flows[flow.Name]
	if len(flow.States) == 0 {
		return fmt.Errorf("flow %s: must declare at least one state", flow.Name)
	}
	if flow.EntryState == "" || flow.EntryState != flow.States[0].Name {
		return fmt.Errorf("flow %s: entry state must be the first declared state", flow.Name)
	}

	flowScope := newScope(c.packageScope)
	for i, parameter := range flow.Parameters {
		if parameter.Name == "board" && len(flow.Board) > 0 {
			return fmt.Errorf("flow %s: parameter name 'board' conflicts with flow board declaration", flow.Name)
		}
		flowScope.define(parameter.Name, signature.parameters[i], false)
	}
	if flow.TurnInput != nil {
		if flow.TurnInput.Name == "board" {
			return fmt.Errorf("flow %s: turn input name 'board' is reserved", flow.Name)
		}
		for _, parameter := range flow.Parameters {
			if parameter.Name == flow.TurnInput.Name {
				return fmt.Errorf("flow %s: turn input '%s' conflicts with construction parameter", flow.Name, flow.TurnInput.Name)
			}
		}
		flowScope.define(flow.TurnInput.Name, *signature.inputType, false)
	}
	boardFields := make(map[string]Type, len(flow.Board))
	if len(flow.Board) > 0 {
		for _, field := range flow.Board {
			if _, exists := boardFields[field.Name]; exists {
				return fmt.Errorf("flow %s: duplicate board field '%s'", flow.Name, field.Name)
			}
			fieldType, err := c.resolveFlowBoardFieldType(field)
			if err != nil {
				return fmt.Errorf("flow %s board field %s: %w", flow.Name, field.Name, err)
			}
			boardFields[field.Name] = fieldType
		}
		flowScope.define("board", Type{Name: "__flow_board_" + flow.Name}, false)
	}
	stateSet := make(map[string]struct{}, len(flow.States))
	for _, state := range flow.States {
		if _, exists := stateSet[state.Name]; exists {
			return fmt.Errorf("flow %s: duplicate state '%s'", flow.Name, state.Name)
		}
		stateSet[state.Name] = struct{}{}
	}

	ctx := functionContext{
		name:       flow.Name,
		returnType: signature.returnType,
		inFlow:     true,
		states:     stateSet,
		boardType:  Type{Name: "__flow_board_" + flow.Name},
		board:      boardFields,
		yieldType:  signature.yieldType,
	}
	for _, state := range flow.States {
		stateCtx := ctx
		stateCtx.inState = true
		stateCtx.stateBase = flowScope
		if _, err := c.checkBlock(flowScope, state.Body, stateCtx); err != nil {
			return err
		}
	}
	return nil
}

func (c checker) resolveFlowBoardFieldType(field ast.BoardField) (Type, error) {
	t, err := c.resolveNonReturnType(field.Type)
	if err != nil {
		return Type{}, err
	}
	if field.AsyncHandle && t.IsFlowInstance {
		return t, nil
	}
	if err := c.validatePersistentFlowBoardType(t, map[string]bool{}); err != nil {
		return Type{}, err
	}
	return t, nil
}

func (c checker) validatePersistentFlowBoardType(t Type, visiting map[string]bool) error {
	for t.IsArray {
		t = peelArrayType(t)
	}
	if t.IsFunction {
		return fmt.Errorf("function-valued board fields are not persistent FLOW values in M0")
	}
	if t.IsFlowInstance || t.Tuple != nil {
		return invalidFlowBoardFieldTypeError(t)
	}
	if t.IsVector || t.IsMatrix {
		t.IsVector = false
		t.IsMatrix = false
		return c.validatePersistentFlowBoardType(t, visiting)
	}
	if t.Name != "" {
		if visiting[t.Name] {
			return nil
		}
		visiting[t.Name] = true
		defer delete(visiting, t.Name)
		if refinement, ok := c.lookupRefinement(t.Name); ok {
			return c.validatePersistentFlowBoardType(refinement.base, visiting)
		}
		if record, ok := c.lookupRecord(t.Name); ok {
			for _, field := range record.fields {
				if err := c.validatePersistentFlowBoardType(field, visiting); err != nil {
					return fmt.Errorf("record %s is not persistent because field type %s is not persistent: %w", t.Name, field, err)
				}
			}
			return nil
		}
		if enum, ok := c.lookupEnum(t.Name); ok {
			for variant, info := range enum.variants {
				if info.payload != nil {
					if err := c.validatePersistentFlowBoardType(*info.payload, visiting); err != nil {
						return fmt.Errorf("enum %s is not persistent because variant %s payload %s is not persistent: %w", t.Name, variant, info.payload, err)
					}
				}
			}
			return nil
		}
		return invalidFlowBoardFieldTypeError(t)
	}
	switch t.Base {
	case BaseTypeBool, BaseTypeInt, BaseTypeFloat, BaseTypeString:
		return nil
	default:
		return invalidFlowBoardFieldTypeError(t)
	}
}

func invalidFlowBoardFieldTypeError(t Type) error {
	return fmt.Errorf("board field type %s is not a deterministic persistent FLOW value; M0 supports Bool, String, Int, Float, arrays, vectors, matrices, records, and enums composed from persistent values", t)
}

func (c checker) checkInlineDataExpr(expr ast.Expr) (Type, error) {
	switch node := expr.(type) {
	case ast.IntegerLiteral:
		return Type{Base: BaseTypeInt, Dimension: node.Dimension}, nil
	case ast.FloatLiteral:
		return Type{Base: BaseTypeFloat, Dimension: node.Dimension}, nil
	case ast.BoolLiteral:
		return Type{Base: BaseTypeBool}, nil
	case ast.StringLiteralExpr:
		return Type{Base: BaseTypeString}, nil
	case ast.FieldAccessExpr:
		enumName, variant, ok := flattenEnumValueExpr(node)
		if !ok {
			return Type{}, fmt.Errorf("enum value must be qualified as EnumName.Variant")
		}
		enumDecl, exists := c.lookupEnum(enumName)
		if !exists {
			return Type{}, fmt.Errorf("unknown enum type: %s", enumName)
		}
		if _, ok := enumDecl.variants[variant]; !ok {
			return Type{}, fmt.Errorf("enum '%s' has no variant '%s'", enumName, variant)
		}
		return Type{Name: enumName}, nil
	default:
		return Type{}, fmt.Errorf("unsupported inline data value")
	}
}

func (c checker) checkBlock(parent *scope, block ast.Block, ctx functionContext) (bool, error) {
	blockScope := newScope(parent)
	if ctx.inState {
		ctx.stateDepth++
	}
	hasReturn := false
	for index, statement := range block.Statements {
		returned, err := c.checkStmt(blockScope, statement, ctx)
		if err != nil {
			return false, err
		}
		if returned {
			hasReturn = true
		}
		if ctx.inState && stmtContainsTurnBoundary(statement) {
			// Conservatively expire activation locals after any possible turn
			// boundary, including enclosing blocks. Never mutate sibling scopes.
			expired := make(map[string]bool)
			for current := blockScope; current != nil && current != ctx.stateBase; current = current.parent {
				for name := range current.values {
					expired[name] = true
				}
				for name := range current.expired {
					expired[name] = true
				}
			}
			blockScope = newScope(ctx.stateBase)
			blockScope.expired = expired
			if ctx.stateDepth > 1 && index+1 < len(block.Statements) {
				switch statement.(type) {
				case ast.YieldStmt, ast.SuspendStmt:
					return false, fmt.Errorf("function %s: statement after nested turn boundary is unreachable; continuation resumes after the containing state statement", ctx.name)
				}
			}
		}
	}
	return hasReturn, nil
}

func stmtContainsTurnBoundary(stmt ast.Stmt) bool {
	switch node := stmt.(type) {
	case ast.YieldStmt, ast.SuspendStmt:
		return true
	case ast.ForStmt:
		return blockContainsTurnBoundary(node.Body)
	case ast.WhileStmt:
		return blockContainsTurnBoundary(node.Body)
	case ast.MatchStmt:
		return blockContainsTurnBoundary(node.OkBody) || blockContainsTurnBoundary(node.ErrBody)
	case ast.IfStmt:
		if blockContainsTurnBoundary(node.ThenBody) {
			return true
		}
		return node.ElseBody != nil && blockContainsTurnBoundary(*node.ElseBody)
	case ast.WhenStmt:
		for _, c := range node.Cases {
			if whenActionContainsTurnBoundary(c.Action) {
				return true
			}
		}
		return whenActionContainsTurnBoundary(node.Else)
	default:
		return false
	}
}

func blockContainsTurnBoundary(block ast.Block) bool {
	for _, stmt := range block.Statements {
		if stmtContainsTurnBoundary(stmt) {
			return true
		}
	}
	return false
}

func whenActionContainsTurnBoundary(action ast.WhenAction) bool {
	if _, ok := action.(ast.WhenSuspendAction); ok {
		return true
	}
	block, ok := action.(ast.WhenBlockAction)
	if !ok {
		return false
	}
	return blockContainsTurnBoundary(ast.Block{Statements: block.Statements})
}

func genericUnhandledFallibleMessage() string {
	return "fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error"
}

func unhandledFallibleMessage(expr ast.Expr) string {
	if isResultFlowCall(expr) {
		return "Result(machine) is fallible because a flow may not have completed. Use Result(machine)! in tests when completion is required, Result(machine)? to propagate, or match Result(machine) to handle the not-completed/error case. For non-result inspection, use Active(machine), Complete(machine), or StateHistory(machine)."
	}
	if isBoardSnapshotFlowCall(expr) {
		return "BoardSnapshot(machine) is fallible because not every flow has a board and snapshot extraction can fail. Use BoardSnapshot(machine)! when the flow is known to declare a board, ? to propagate, or match to handle failure."
	}
	return genericUnhandledFallibleMessage()
}

func isResultFlowCall(expr ast.Expr) bool {
	call, ok := expr.(ast.CallExpr)
	if !ok {
		return false
	}
	return calleeEndsWithIdentifier(call.Callee, "Result")
}

func isBoardSnapshotFlowCall(expr ast.Expr) bool {
	call, ok := expr.(ast.CallExpr)
	if !ok {
		return false
	}
	return calleeEndsWithIdentifier(call.Callee, "BoardSnapshot")
}

func calleeEndsWithIdentifier(expr ast.Expr, target string) bool {
	switch node := expr.(type) {
	case ast.IdentifierExpr:
		return node.Name == target
	case ast.FieldAccessExpr:
		return node.Field == target
	default:
		return false
	}
}
func (c checker) checkStmt(scope *scope, stmt ast.Stmt, ctx functionContext) (bool, error) {
	switch node := stmt.(type) {
	case ast.LetStmt:
		valueType, err := c.checkLetValue(scope, node, ctx)
		if err != nil {
			return false, fmt.Errorf("function %s: let %s: %w", ctx.name, node.Name, err)
		}
		constant, known := c.evalConstantExpr(scope, node.Value)
		scope.define(node.Name, valueType, false)
		if known {
			scope.defineConstant(node.Name, conformConstant(constant, valueType))
		}
		return false, nil
	case ast.VarStmt:
		var expected *Type
		if node.TypeHint != nil {
			resolved, resolveErr := c.resolveNonReturnType(*node.TypeHint)
			if resolveErr != nil {
				return false, fmt.Errorf("function %s: var %s: %w", ctx.name, node.Name, resolveErr)
			}
			resolved = localUIType(resolved, ctx)
			expected = &resolved
		}
		valueType, err := c.checkExprWithExpected(scope, node.Value, ctx, expected)
		if err != nil {
			return false, fmt.Errorf("function %s: var %s: %w", ctx.name, node.Name, err)
		}
		if valueType.Fallible {
			return false, fmt.Errorf("function %s: var %s: %s", ctx.name, node.Name, unhandledFallibleMessage(node.Value))
		}
		if valueType.ValueType.Base == BaseTypeVoid {
			return false, fmt.Errorf("function %s: var %s: Void result cannot be used as a value", ctx.name, node.Name)
		}
		if expected != nil {
			if !isAssignable(valueType.ValueType, *expected) {
				if !c.isRefinedExpected(*expected) {
					return false, fmt.Errorf("function %s: var %s: expected %s, got %s", ctx.name, node.Name, *expected, valueType.ValueType)
				}
				if err := c.admitRefined(scope, node.Value, valueType.ValueType, *expected); err != nil {
					return false, fmt.Errorf("function %s: var %s: %w", ctx.name, node.Name, err)
				}
			}
		}
		if expected != nil {
			valueType.ValueType = *expected
		}
		scope.define(node.Name, valueType.ValueType, true)
		return false, nil
	case ast.AssignStmt:
		target, ok := scope.lookup(node.Name)
		if !ok {
			return false, fmt.Errorf("function %s: unknown binding '%s'", ctx.name, node.Name)
		}
		if !target.mutable {
			if target.captured {
				return false, fmt.Errorf("function %s: cannot assign to captured value '%s'; captures are immutable snapshots", ctx.name, node.Name)
			}
			return false, fmt.Errorf("function %s: cannot assign to immutable binding '%s'; use `var %s = ...` for bindings that must be reassigned, or bind a new value with `let`", ctx.name, node.Name, node.Name)
		}
		valueType, err := c.checkExprWithExpected(scope, node.Value, ctx, &target.valueType)
		if err != nil {
			return false, fmt.Errorf("function %s: assignment to %s: %w", ctx.name, node.Name, err)
		}
		if valueType.Fallible {
			return false, fmt.Errorf("function %s: assignment to %s: %s", ctx.name, node.Name, unhandledFallibleMessage(node.Value))
		}
		if valueType.ValueType.Tuple != nil {
			return false, fmt.Errorf("function %s: assignment to %s: tuple return values must be destructured", ctx.name, node.Name)
		}
		if !isAssignable(valueType.ValueType, target.valueType) {
			if !c.isRefinedExpected(target.valueType) {
				return false, fmt.Errorf("function %s: assignment to %s: expected %s, got %s", ctx.name, node.Name, target.valueType, valueType.ValueType)
			}
			if err := c.admitRefined(scope, node.Value, valueType.ValueType, target.valueType); err != nil {
				return false, fmt.Errorf("function %s: assignment to %s: %w", ctx.name, node.Name, err)
			}
		}
		return false, nil
	case ast.DestructureAssignStmt:
		valueType, err := c.checkExpr(scope, node.Value, ctx)
		if err != nil {
			return false, fmt.Errorf("function %s: destructuring assignment: %w", ctx.name, err)
		}
		if valueType.Fallible {
			return false, fmt.Errorf("function %s: destructuring assignment: %s", ctx.name, unhandledFallibleMessage(node.Value))
		}
		if valueType.ValueType.Tuple == nil {
			return false, fmt.Errorf("function %s: destructuring assignment requires tuple return/value", ctx.name)
		}
		if len(node.Names) != len(valueType.ValueType.Tuple.Elements) {
			return false, fmt.Errorf("function %s: destructuring assignment expected %d targets, got %d", ctx.name, len(valueType.ValueType.Tuple.Elements), len(node.Names))
		}
		for i, name := range node.Names {
			target, ok := scope.lookup(name)
			if !ok {
				scope.define(name, valueType.ValueType.Tuple.Elements[i], false)
				continue
			}
			if !target.mutable {
				return false, fmt.Errorf("function %s: cannot assign to immutable binding '%s'; use `var %s = ...` for bindings that must be reassigned, or bind a new value with `let`", ctx.name, name, name)
			}
			if !isAssignable(valueType.ValueType.Tuple.Elements[i], target.valueType) {
				return false, fmt.Errorf("function %s: destructuring assignment tuple element %d to %s: expected %s, got %s", ctx.name, i, name, target.valueType, valueType.ValueType.Tuple.Elements[i])
			}
		}
		return false, nil
	case ast.IndexAssignStmt:
		target, ok := scope.lookup(node.Target)
		if !ok {
			return false, fmt.Errorf("function %s: unknown binding '%s'", ctx.name, node.Target)
		}
		if !target.mutable {
			return false, fmt.Errorf("function %s: cannot assign to immutable binding '%s'; use `var %s = ...` for bindings that must be reassigned, or bind a new value with `let`", ctx.name, node.Target, node.Target)
		}
		if err := checkIndexAssignmentTarget(c, scope, node.Indices, node.Value, target.valueType, ctx, "index assignment"); err != nil {
			return false, err
		}
		return false, nil
	case ast.FieldIndexAssignStmt:
		if !ctx.inState {
			return false, fmt.Errorf("function %s: board field index assignment is only valid for `board.field[i] = ...` inside flow state bodies", ctx.name)
		}
		if node.Target != "board" {
			return false, fmt.Errorf("function %s: inside flow state bodies, field index assignment is only supported on `board`, e.g. `board.Values[i] = value`", ctx.name)
		}
		target, ok := scope.lookup(node.Target)
		if !ok {
			return false, fmt.Errorf("function %s: unknown binding '%s'", ctx.name, node.Target)
		}
		var fieldType Type
		if ctx.board != nil && target.valueType == ctx.boardType {
			var exists bool
			fieldType, exists = ctx.board[node.Field]
			if !exists {
				return false, fmt.Errorf("function %s: type '%s' has no field '%s'", ctx.name, target.valueType.Name, node.Field)
			}
		} else {
			return false, fmt.Errorf("function %s: board field index assignment requires board to be a record type, got %s", ctx.name, target.valueType)
		}
		if err := checkIndexAssignmentTarget(c, scope, node.Indices, node.Value, fieldType, ctx, "board field index assignment"); err != nil {
			return false, err
		}
		return false, nil
	case ast.FieldAssignStmt:
		if !ctx.inState {
			return false, fmt.Errorf("function %s: field assignment (`x.field = ...`) is only valid for `board.field` inside flow state bodies; for records, use immutable update (`x = x with { Field: value }`)", ctx.name)
		}
		if node.Target != "board" {
			return false, fmt.Errorf("function %s: inside flow state bodies, field assignment is only supported on `board`, e.g. `board.Count = board.Count + 1`; ordinary records are immutable and must use `with`", ctx.name)
		}
		target, ok := scope.lookup(node.Target)
		if !ok {
			return false, fmt.Errorf("function %s: unknown binding '%s'", ctx.name, node.Target)
		}
		var fieldType Type
		if ctx.board != nil && target.valueType == ctx.boardType {
			var exists bool
			fieldType, exists = ctx.board[node.Field]
			if !exists {
				return false, fmt.Errorf("function %s: type '%s' has no field '%s'", ctx.name, target.valueType.Name, node.Field)
			}
		} else {
			recordDecl, recordOk := c.lookupRecord(target.valueType.Name)
			if !recordOk || target.valueType.IsArray || target.valueType.Base != "" {
				return false, fmt.Errorf("function %s: board field assignment requires board to be a record type, got %s", ctx.name, target.valueType)
			}
			var exists bool
			fieldType, exists = recordDecl.fields[node.Field]
			if !exists {
				return false, fmt.Errorf("function %s: type '%s' has no field '%s'", ctx.name, target.valueType.Name, node.Field)
			}
		}
		valueType, err := c.checkExprWithExpected(scope, node.Value, ctx, c.optionExpected(&fieldType))
		if err != nil {
			return false, fmt.Errorf("function %s: assignment to %s.%s: %w", ctx.name, node.Target, node.Field, err)
		}
		if valueType.Fallible {
			return false, fmt.Errorf("function %s: assignment to %s.%s: %s", ctx.name, node.Target, node.Field, unhandledFallibleMessage(node.Value))
		}
		if !isAssignable(valueType.ValueType, fieldType) {
			if !c.isRefinedExpected(fieldType) {
				return false, fmt.Errorf("function %s: assignment to %s.%s: expected %s, got %s", ctx.name, node.Target, node.Field, fieldType, valueType.ValueType)
			}
			if err := c.admitRefined(scope, node.Value, valueType.ValueType, fieldType); err != nil {
				return false, fmt.Errorf("function %s: assignment to %s.%s: %w", ctx.name, node.Target, node.Field, err)
			}
		}
		return false, nil
	case ast.ReturnStmt:
		if node.Value == nil {
			if ctx.returnType.Base != BaseTypeVoid {
				return false, fmt.Errorf("function %s: function expects %s, but return has no value", ctx.name, ctx.returnType)
			}
			return true, nil
		}
		if ctx.returnType.Base == BaseTypeVoid && !ctx.isFallible {
			return false, fmt.Errorf("function %s: Void function cannot return a value", ctx.name)
		}
		valueType, err := c.checkExprWithExpected(scope, node.Value, ctx, c.optionExpected(&ctx.returnType))
		if err != nil {
			return false, fmt.Errorf("function %s: %w", ctx.name, err)
		}
		if valueType.Fallible {
			return false, fmt.Errorf("function %s: return value must not be fallible; handle it with '?', '!', or match", ctx.name)
		}
		if ctx.returnType.Base == BaseTypeVoid && valueType.ValueType != (Type{Base: BaseTypeError}) {
			return false, fmt.Errorf("function %s: Void function cannot return a value", ctx.name)
		}
		if ctx.isFallible {
			if ctx.isRefinementConstructor && valueType.ValueType != (Type{Base: BaseTypeError}) {
				refinement, ok := c.refinements[ctx.returnType.Name]
				if ok && isAssignable(valueType.ValueType, refinement.base) {
					return true, nil
				}
			}
			if isAssignable(valueType.ValueType, ctx.returnType) || valueType.ValueType == (Type{Base: BaseTypeError}) {
				return true, nil
			}
			if valueType.ValueType != (Type{Base: BaseTypeError}) {
				if err := c.admitRefined(scope, node.Value, valueType.ValueType, ctx.returnType); err == nil {
					return true, nil
				}
			}
			return false, fmt.Errorf("function %s: function expects %s or Error, but return is %s", ctx.name, ctx.returnType, valueType.ValueType)
		}
		if !isAssignable(valueType.ValueType, ctx.returnType) {
			if !c.isRefinedExpected(ctx.returnType) {
				if ctx.returnType.Base == BaseTypeUI && valueType.ValueType.Base == BaseTypeUI {
					return false, fmt.Errorf("function %s: function returns %s, but this view is %s%s", ctx.name, uiMessageLabel(ctx.returnType.UIMessage), uiMessageLabel(valueType.ValueType.UIMessage), uiAnnotationHint(valueType.ValueType))
				}
				return false, fmt.Errorf("function %s: function expects %s, but return is %s", ctx.name, ctx.returnType, valueType.ValueType)
			}
			if err := c.admitRefined(scope, node.Value, valueType.ValueType, ctx.returnType); err != nil {
				return false, fmt.Errorf("function %s: invalid refined return: %w", ctx.name, err)
			}
		}
		return true, nil
	case ast.ExprStmt:
		if !isPermittedExpressionStatementCall(node.Value) {
			return false, fmt.Errorf("function %s: This standalone expression cannot be ran. In Oct, a statement like this must be a function call (for side effects), an assignment, or a return. If you meant to keep the value, assign it to a variable; if you meant to return it, use return.", ctx.name)
		}
		valueType, err := c.checkExpr(scope, node.Value, ctx)
		if err != nil {
			return false, fmt.Errorf("function %s: %w", ctx.name, err)
		}
		if valueType.Fallible {
			return false, fmt.Errorf("function %s: expression statement must not be fallible; %s", ctx.name, unhandledFallibleMessage(node.Value))
		}
		if call, ok := node.Value.(ast.CallExpr); ok {
			if callee, direct := flattenDirectCallName(call.Callee); direct && callee == "Require" {
				condition, evaluable := c.evalConstantExpr(scope, call.Arguments[0])
				location := ctx.sourcePath
				if location == "" {
					location = "<source>"
				}
				location = fmt.Sprintf("%s:%d:%d", location, call.Line, call.Column)
				if !evaluable || condition.kind != constantBool {
					return false, fmt.Errorf("%s: requirement in %s cannot be evaluated at compile time", location, ctx.name)
				}
				message := ""
				if len(call.Arguments) == 2 {
					m, ok := c.evalConstantExpr(scope, call.Arguments[1])
					if !ok || m.kind != constantString {
						return false, fmt.Errorf("%s: requirement explanation must be a compile-time String", location)
					}
					message = m.text
				}
				if !condition.boolean {
					conditionText := formatRequirementExpr(call.Arguments[0])
					if message != "" {
						return false, fmt.Errorf("%s: compile-time requirement failed in %s: %s (condition: %s)", location, ctx.name, message, conditionText)
					}
					return false, fmt.Errorf("%s: compile-time requirement failed in %s (condition: %s)", location, ctx.name, conditionText)
				}
			}
		}
		return false, nil
	case ast.ForStmt:
		rangeType, err := c.checkExpr(scope, node.Range, ctx)
		if err != nil {
			return false, fmt.Errorf("function %s: for %s: %w", ctx.name, node.Name, err)
		}
		if rangeType.Fallible {
			return false, fmt.Errorf("function %s: for %s: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", ctx.name, node.Name)
		}
		if rangeType.ValueType != (Type{Base: BaseTypeRange}) {
			return false, fmt.Errorf("function %s: for %s: range expression expects Range, got %s", ctx.name, node.Name, rangeType.ValueType)
		}
		if rangeExpr, ok := node.Range.(ast.RangeExpr); ok {
			if rangeExpr.Start == nil || rangeExpr.End == nil {
				return false, fmt.Errorf("function %s: for %s: for loop range requires start and end", ctx.name, node.Name)
			}
			if node.Direction == ast.ForDirectionDesc && rangeExpr.Step != nil {
				return false, fmt.Errorf("function %s: for %s: for loop cannot use both step and descend", ctx.name, node.Name)
			}
			if node.Direction == ast.ForDirectionDesc {
				if startValue, startOK := staticIntegerValue(rangeExpr.Start); startOK {
					if endValue, endOK := staticIntegerValue(rangeExpr.End); endOK && startValue < endValue {
						return false, fmt.Errorf("function %s: for %s: descending range start must be greater than or equal to end, got %d..%d", ctx.name, node.Name, startValue, endValue)
					}
				}
			}
		}
		if node.Direction == ast.ForDirectionDesc && node.DescendStep != nil {
			descendType, err := c.checkExpr(scope, node.DescendStep, ctx)
			if err != nil {
				return false, fmt.Errorf("function %s: for %s: %w", ctx.name, node.Name, err)
			}
			if descendType.Fallible {
				return false, fmt.Errorf("function %s: for %s: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", ctx.name, node.Name)
			}
			if descendType.ValueType != (Type{Base: BaseTypeInt}) {
				return false, fmt.Errorf("function %s: for %s: descending for loop descend step must be Int, got %s", ctx.name, node.Name, descendType.ValueType)
			}
			if stepValue, ok := staticIntegerValue(node.DescendStep); ok && stepValue <= 0 {
				return false, fmt.Errorf("function %s: for %s: descending for loop requires positive descend step, got %d", ctx.name, node.Name, stepValue)
			}
		}
		loopScope := newScope(scope)
		loopScope.define(node.Name, Type{Base: BaseTypeInt}, false)
		_, err = c.checkBlock(loopScope, node.Body, ctx)
		if err != nil {
			return false, err
		}
		return false, nil
	case ast.MatchStmt:
		subjectType, err := c.checkExpr(scope, node.Subject, ctx)
		if err != nil {
			return false, fmt.Errorf("function %s: match: %w", ctx.name, err)
		}
		if !subjectType.Fallible {
			return false, fmt.Errorf("function %s: match requires fallible expression", ctx.name)
		}

		okScope := newScope(scope)
		okScope.define(node.OkName, subjectType.ValueType, false)
		okReturned, err := c.checkBlock(okScope, node.OkBody, ctx)
		if err != nil {
			return false, err
		}

		errScope := newScope(scope)
		errScope.define(node.ErrName, Type{Base: BaseTypeError}, false)
		errReturned, err := c.checkBlock(errScope, node.ErrBody, ctx)
		if err != nil {
			return false, err
		}

		return okReturned && errReturned, nil
	case ast.IfStmt:
		if isDecisionLadderElseIf(node) {
			return false, fmt.Errorf("function %s: %s", ctx.name, decisionLadderIfElseDiagnostic)
		}
		conditionType, err := c.checkExpr(scope, node.Condition, ctx)
		if err != nil {
			return false, fmt.Errorf("function %s: if condition: %w", ctx.name, err)
		}
		if conditionType.Fallible {
			return false, fmt.Errorf("function %s: if condition: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", ctx.name)
		}
		if conditionType.ValueType != (Type{Base: BaseTypeBool}) {
			return false, fmt.Errorf("function %s: if condition must be Bool, got %s", ctx.name, conditionType.ValueType)
		}

		thenReturned, err := c.checkBlock(scope, node.ThenBody, ctx)
		if err != nil {
			return false, err
		}
		if node.ElseBody == nil {
			return false, nil
		}
		elseReturned, err := c.checkBlock(scope, *node.ElseBody, ctx)
		if err != nil {
			return false, err
		}
		return thenReturned && elseReturned, nil
	case ast.WhileStmt:
		conditionType, err := c.checkExpr(scope, node.Condition, ctx)
		if err != nil {
			return false, fmt.Errorf("function %s: while condition: %w", ctx.name, err)
		}
		if conditionType.Fallible {
			return false, fmt.Errorf("function %s: while condition: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", ctx.name)
		}
		if conditionType.ValueType != (Type{Base: BaseTypeBool}) {
			return false, fmt.Errorf("function %s: while condition must be Bool, got %s", ctx.name, conditionType.ValueType)
		}

		_, err = c.checkBlock(scope, node.Body, ctx)
		if err != nil {
			return false, err
		}
		return false, nil
	case ast.PrometheusStmt:
		return c.checkBlock(scope, node.Body, ctx)
	case ast.GotoStmt:
		if !ctx.inState {
			return false, fmt.Errorf("function %s: goto is only valid inside flow state bodies", ctx.name)
		}
		if _, ok := ctx.states[node.Target]; !ok {
			return false, fmt.Errorf("flow %s: goto target '%s' does not exist", ctx.name, node.Target)
		}
		return false, nil
	case ast.SuspendStmt:
		if !ctx.inState {
			return false, fmt.Errorf("function %s: suspend is only valid inside flow state bodies", ctx.name)
		}
		return false, nil
	case ast.YieldStmt:
		if !ctx.inState {
			return false, fmt.Errorf("function %s: yield is only valid inside flow state bodies", ctx.name)
		}
		if ctx.yieldType == nil {
			return false, fmt.Errorf("flow %s: yield requires a declared 'yields T' contract", ctx.name)
		}
		actual, err := c.checkExprWithExpected(scope, node.Value, ctx, ctx.yieldType)
		if err != nil {
			return false, fmt.Errorf("flow %s: yield: %w", ctx.name, err)
		}
		if actual.Fallible {
			return false, fmt.Errorf("flow %s: yield expression must not be fallible", ctx.name)
		}
		if !isAssignable(actual.ValueType, *ctx.yieldType) {
			return false, fmt.Errorf("flow %s: yield expects %s, got %s", ctx.name, *ctx.yieldType, actual.ValueType)
		}
		return false, nil
	case ast.RememberStmt:
		if !ctx.inState {
			return false, fmt.Errorf("function %s: remember is only valid inside flow state bodies", ctx.name)
		}
		return false, nil
	case ast.ResumeStmt:
		if !ctx.inState {
			return false, fmt.Errorf("function %s: resume is only valid inside flow state bodies", ctx.name)
		}
		return false, nil
	case ast.WhenStmt:
		if !ctx.inState {
			return false, fmt.Errorf("function %s: guard when is only valid inside flow state bodies; outside flows use switch or when utility", ctx.name)
		}
		if node.Else == nil {
			return false, fmt.Errorf("function %s: when requires else branch", ctx.name)
		}
		caseReturns := make([]bool, 0, len(node.Cases))
		for _, whenCase := range node.Cases {
			conditionType, err := c.checkExpr(scope, whenCase.Condition, ctx)
			if err != nil {
				return false, fmt.Errorf("function %s: when case condition: %w", ctx.name, err)
			}
			if conditionType.Fallible {
				return false, fmt.Errorf("function %s: when case condition: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", ctx.name)
			}
			if conditionType.ValueType != (Type{Base: BaseTypeBool}) {
				return false, fmt.Errorf("function %s: when case condition must be Bool, got %s", ctx.name, conditionType.ValueType)
			}
			returned, err := c.checkWhenAction(scope, whenCase.Action, ctx)
			if err != nil {
				return false, err
			}
			caseReturns = append(caseReturns, returned)
		}
		elseReturned, err := c.checkWhenAction(scope, node.Else, ctx)
		if err != nil {
			return false, err
		}
		allReturned := elseReturned
		for _, caseReturned := range caseReturns {
			allReturned = allReturned && caseReturned
		}
		return allReturned, nil
	default:
		return false, fmt.Errorf("function %s: unsupported statement %T", ctx.name, stmt)
	}
}

func checkIndexAssignmentTarget(c checker, scope *scope, indices []ast.Expr, value ast.Expr, targetType Type, ctx functionContext, label string) error {
	if len(indices) == 0 {
		return fmt.Errorf("function %s: %s requires at least one index", ctx.name, label)
	}
	for _, idxExpr := range indices {
		indexType, err := c.checkExpr(scope, idxExpr, ctx)
		if err != nil {
			return fmt.Errorf("function %s: %s: %w", ctx.name, label, err)
		}
		if indexType.Fallible {
			return fmt.Errorf("function %s: %s: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", ctx.name, label)
		}
		if indexType.ValueType != (Type{Base: BaseTypeInt}) {
			return fmt.Errorf("function %s: %s indices must be Int", ctx.name, label)
		}
	}

	var elementType Type
	wholeRowAssignment := false
	// `value ...` can complete a row of a two-dimensional array. Both lanes
	// implement whole-row assignment at that depth and no other.
	rowFillSupported := targetType.IsArray && targetType.ArrayDepth == 2
	switch {
	case targetType.IsArray:
		elementType = targetType
		for range indices {
			if !elementType.IsArray {
				return fmt.Errorf("function %s: nested array index assignment has too many indices for %s", ctx.name, targetType)
			}
			elementType = peelArrayType(elementType)
		}
		wholeRowAssignment = len(indices) == 1 && elementType.IsArray
	case targetType.IsMatrix:
		if len(indices) != 2 {
			return fmt.Errorf("function %s: matrix index assignment (`x[i, j] = ...`) requires exactly 2 indices, got %d", ctx.name, len(indices))
		}
		elementType = Type{Base: targetType.Base, Dimension: targetType.Dimension}
	default:
		return fmt.Errorf("function %s: index assignment (`x[i] = ...`) requires an array or matrix target, got %s. For records, use immutable update (`x = x with { Field: value }`); for scalars, assign the whole value", ctx.name, targetType)
	}

	var valueType ExprType
	var err error
	if literal, fill := ast.EndsInFill(value); fill && wholeRowAssignment {
		// The row being replaced fixes the length, so the new row may end in
		// `value ...`.
		if !rowFillSupported {
			return fmt.Errorf("function %s: %s: `value ...` fills a row of a two-dimensional array; for a deeper array, write a count, as in `[value ... n]`", ctx.name, label)
		}
		var filledType Type
		filledType, err = c.checkArrayLiteral(scope, literal, ctx, &elementType, true)
		valueType = ExprType{ValueType: filledType}
	} else {
		valueType, err = c.checkExprWithExpected(scope, value, ctx, c.optionExpected(&elementType))
	}
	if err != nil {
		return fmt.Errorf("function %s: %s: %w", ctx.name, label, err)
	}
	if valueType.Fallible {
		return fmt.Errorf("function %s: %s: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", ctx.name, label)
	}
	if !isAssignable(valueType.ValueType, elementType) {
		if !c.isRefinedExpected(elementType) {
			if wholeRowAssignment {
				if !valueType.ValueType.IsArray {
					return fmt.Errorf("function %s: row assignment requires an array row value", ctx.name)
				}
				return fmt.Errorf("function %s: row element type mismatch: expected %s, got %s", ctx.name, elementType, valueType.ValueType)
			}
			return fmt.Errorf("function %s: assigned value type does not match indexed element type", ctx.name)
		}
		err := c.admitRefined(scope, value, valueType.ValueType, elementType)
		if err != nil {
			if wholeRowAssignment {
				if !valueType.ValueType.IsArray {
					return fmt.Errorf("function %s: row assignment requires an array row value", ctx.name)
				}
				return fmt.Errorf("function %s: row element type mismatch: %w", ctx.name, err)
			}
			return fmt.Errorf("function %s: invalid refined array element assignment: %w", ctx.name, err)
		}
	}
	return nil
}

func isPermittedExpressionStatementCall(expr ast.Expr) bool {
	switch node := expr.(type) {
	case ast.CallExpr:
		return true
	case ast.ParenExpr:
		return isPermittedExpressionStatementCall(node.Inner)
	case ast.UnwrapExpr:
		return isPermittedExpressionStatementCall(node.Inner)
	case ast.PropagateExpr:
		// `Save(path, value)?`: the call is made for its effect, and its
		// error goes to the caller.
		return isPermittedExpressionStatementCall(node.Inner)
	default:
		return false
	}
}

func (c checker) checkWhenAction(scope *scope, action ast.WhenAction, ctx functionContext) (bool, error) {
	switch node := action.(type) {
	case ast.WhenGotoAction:
		if _, ok := ctx.states[node.Target]; !ok {
			return false, fmt.Errorf("flow %s: goto target '%s' does not exist", ctx.name, node.Target)
		}
		return false, nil
	case ast.WhenSuspendAction:
		return false, nil
	case ast.WhenReturnAction:
		return c.checkStmt(scope, ast.ReturnStmt{Value: node.Value}, ctx)
	case ast.WhenBlockAction:
		if len(node.Statements) == 0 {
			return false, fmt.Errorf("function %s: when block action must contain at least one statement", ctx.name)
		}
		for i, statement := range node.Statements {
			switch statement.(type) {
			case ast.RememberStmt, ast.ResumeStmt, ast.GotoStmt, ast.SuspendStmt, ast.ReturnStmt, ast.FieldAssignStmt, ast.FieldIndexAssignStmt:
				// allowed
			default:
				return false, fmt.Errorf("function %s: a `when` action block may only contain flow-control actions (`remember`, `resume`, `goto`, `suspend`, `return`) and `board.field = ...` updates; move ordinary computation before the `when`, or use a normal block outside the flow guard", ctx.name)
			}
			isLast := i == len(node.Statements)-1
			if !isLast {
				switch statement.(type) {
				case ast.ReturnStmt, ast.GotoStmt, ast.SuspendStmt, ast.ResumeStmt:
					return false, fmt.Errorf("function %s: when block action has unreachable statements after control transfer", ctx.name)
				}
			}
		}
		switch node.Statements[len(node.Statements)-1].(type) {
		case ast.ReturnStmt, ast.GotoStmt, ast.SuspendStmt, ast.ResumeStmt:
			// required for deterministic when action lowering.
		default:
			return false, fmt.Errorf("function %s: a `when` action block must end with a control transfer (`goto`, `suspend`, `resume`, or `return`) so the flow transition is deterministic", ctx.name)
		}
		return c.checkBlock(scope, ast.Block{Statements: node.Statements}, ctx)
	default:
		return false, fmt.Errorf("function %s: when branch action must be goto, suspend, return, or action block", ctx.name)
	}
}

func isDecisionLadderElseIf(node ast.IfStmt) bool {
	if node.ElseBody == nil || len(node.ElseBody.Statements) != 1 {
		return false
	}
	_, ok := node.ElseBody.Statements[0].(ast.IfStmt)
	return ok
}

func (c checker) checkExpr(scope *scope, expr ast.Expr, ctx functionContext) (ExprType, error) {
	return c.checkExprWithExpected(scope, expr, ctx, nil)
}

func (c checker) checkExprWithExpected(scope *scope, expr ast.Expr, ctx functionContext, expected *Type) (ExprType, error) {
	if construction, ok := ast.AsOptionConstruction(expr); ok {
		return c.checkOptionConstruction(scope, expr.(ast.CallExpr), construction, ctx, expected)
	}
	switch node := expr.(type) {
	case ast.IntegerLiteral:
		return ExprType{ValueType: Type{Base: BaseTypeInt, Dimension: node.Dimension}}, nil
	case ast.FloatLiteral:
		return ExprType{ValueType: Type{Base: BaseTypeFloat, Dimension: node.Dimension}}, nil
	case ast.BoolLiteral:
		return ExprType{ValueType: Type{Base: BaseTypeBool}}, nil
	case ast.StringLiteralExpr:
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	case ast.ArrayLiteralExpr:
		valueType, err := c.checkArrayLiteralExpr(scope, node, ctx, expected)
		if err != nil {
			return ExprType{}, err
		}
		return ExprType{ValueType: valueType}, nil
	case ast.RepeatExpr:
		// The parser builds this node only as an element of a bracket
		// literal, where checkLiteralElement takes it apart.
		return ExprType{}, fmt.Errorf("internal error: `...` reached the typechecker outside an array literal")
	case ast.VectorLiteralExpr:
		valueType, err := c.checkVectorLiteralExpr(scope, node, ctx)
		if err != nil {
			return ExprType{}, err
		}
		return ExprType{ValueType: valueType}, nil
	case ast.MatrixLiteralExpr:
		valueType, err := c.checkMatrixLiteralExpr(scope, node, ctx)
		if err != nil {
			return ExprType{}, err
		}
		return ExprType{ValueType: valueType}, nil
	case ast.IdentifierExpr:
		valueBinding, ok := scope.lookup(node.Name)
		if ok {
			return ExprType{ValueType: valueBinding.valueType}, nil
		}
		if signature, exists := c.functions[node.Name]; exists {
			functionType := signature.asType()
			c.functionTypes[functionType.FunctionSignature] = signature
			return ExprType{ValueType: functionType}, nil
		}
		if ctx.outerLocalScope != nil {
			if _, exists := ctx.outerLocalScope.lookup(node.Name); exists {
				return ExprType{}, fmt.Errorf("outer local '%s' is not captured; add it to 'with { ... }'", node.Name)
			}
		}
		if node.Name == ast.OptionNoneVariant || node.Name == ast.OptionSomeVariant {
			return ExprType{}, fmt.Errorf("undefined variable: %s; the variants of an Option are written `Option.None` and `Option.Some(value)`", node.Name)
		}
		for current := scope; current != nil; current = current.parent {
			if current.expired[node.Name] {
				return ExprType{}, fmt.Errorf("state local '%s' expired at a turn boundary; persist its value on board", node.Name)
			}
		}
		return ExprType{}, fmt.Errorf("undefined variable: %s", node.Name)
	case ast.FunctionExpr:
		return c.checkFunctionExpr(scope, node, ctx)
	case ast.CallExpr:
		return c.checkCallExpr(scope, node, ctx)
	case ast.RecordLiteralExpr:
		return c.checkRecordLiteralExpr(scope, node, ctx)
	case ast.RecordUpdateExpr:
		return c.checkRecordUpdateExpr(scope, node, ctx)
	case ast.EnumValueExpr:
		enumDecl, ok := c.lookupEnum(node.EnumName)
		if !ok {
			return ExprType{}, fmt.Errorf("unknown enum type: %s", node.EnumName)
		}
		variant, ok := enumDecl.variants[node.Variant]
		if !ok {
			return ExprType{}, fmt.Errorf("enum '%s' has no variant '%s'", node.EnumName, node.Variant)
		}
		if variant.payload != nil {
			return ExprType{ValueType: c.variantConstructorType(node.EnumName, *variant.payload)}, nil
		}
		return ExprType{ValueType: Type{Name: node.EnumName}}, nil
	case ast.IndexExpr:
		targetType, err := c.checkExpr(scope, node.Target, ctx)
		if err != nil {
			return ExprType{}, err
		}
		if targetType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if refinement, ok := c.lookupRefinement(targetType.ValueType.Name); ok && targetType.ValueType.ArrayDepth == refinement.base.ArrayDepth {
			targetType.ValueType = refinement.base
		}
		indexTypes := make([]Type, 0, len(node.Indices))
		for _, idxExpr := range node.Indices {
			indexType, err := c.checkExpr(scope, idxExpr, ctx)
			if err != nil {
				return ExprType{}, err
			}
			if indexType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			indexTypes = append(indexTypes, indexType.ValueType)
		}
		if table, ok := c.lookupRecord(targetType.ValueType.Name); ok && table.isTable && !targetType.ValueType.IsArray {
			if len(node.Indices) != 1 {
				return ExprType{}, fmt.Errorf("record table indexing requires exactly 1 row index, got %d", len(node.Indices))
			}
			if indexTypes[0] != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("record table row index must be Int, got %s", indexTypes[0])
			}
			rowType := table.rowType
			if strings.Contains(targetType.ValueType.Name, ".") {
				pkg, _, _ := splitQualifiedTypeName(targetType.ValueType.Name)
				rowType = pkg + "." + rowType
			}
			return ExprType{ValueType: Type{Name: rowType}}, nil
		}
		switch {
		case targetType.ValueType == (Type{Base: BaseTypeBytes}):
			if len(node.Indices) != 1 {
				return ExprType{}, fmt.Errorf("bytes indexing requires exactly 1 index, got %d", len(node.Indices))
			}
			if indexTypes[0] != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("bytes indexing index must be Int, got %s", indexTypes[0])
			}
			return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
		case targetType.ValueType.IsArray:
			if len(node.Indices) != 1 {
				return ExprType{}, fmt.Errorf("array indexing requires exactly 1 index, got %d", len(node.Indices))
			}
			if indexTypes[0] != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("array indexing index must be Int, got %s", indexTypes[0])
			}
			return ExprType{ValueType: peelArrayType(targetType.ValueType)}, nil
		case targetType.ValueType.IsVector:
			if len(node.Indices) != 1 {
				return ExprType{}, fmt.Errorf("vector indexing requires exactly 1 index, got %d", len(node.Indices))
			}
			if indexTypes[0] == (Type{Base: BaseTypeInt}) {
				return ExprType{ValueType: Type{Base: targetType.ValueType.Base, Dimension: targetType.ValueType.Dimension}}, nil
			}
			if indexTypes[0] == (Type{Base: BaseTypeIndex}) {
				labels, hasLabels := einsteinIndexNames(node)
				return ExprType{
					ValueType: Type{Base: targetType.ValueType.Base, Dimension: targetType.ValueType.Dimension, IsVector: true},
					EinTerm: &einsteinTermType{
						ScalarType: Type{Base: targetType.ValueType.Base, Dimension: targetType.ValueType.Dimension},
						Rank:       1,
						Labels:     labels,
						HasLabels:  hasLabels,
					},
				}, nil
			}
			return ExprType{}, fmt.Errorf("vector indexing expects either [Int] element access or [Index] Einstein term access, got [%s]", indexTypes[0])
		case targetType.ValueType.IsMatrix:
			if len(node.Indices) != 2 {
				return ExprType{}, fmt.Errorf("matrix indexing requires exactly 2 indices, got %d", len(node.Indices))
			}
			allInt := indexTypes[0] == (Type{Base: BaseTypeInt}) && indexTypes[1] == (Type{Base: BaseTypeInt})
			allIndex := indexTypes[0] == (Type{Base: BaseTypeIndex}) && indexTypes[1] == (Type{Base: BaseTypeIndex})
			if allInt {
				return ExprType{ValueType: Type{Base: targetType.ValueType.Base, Dimension: targetType.ValueType.Dimension}}, nil
			}
			if allIndex {
				labels, hasLabels := einsteinIndexNames(node)
				if hasLabels && labels[0] == labels[1] {
					return ExprType{}, fmt.Errorf("trace-style contraction '[%s,%s]' is not supported in M3; use Trace(...) for now", labels[0], labels[1])
				}
				return ExprType{
					ValueType: Type{Base: targetType.ValueType.Base, Dimension: targetType.ValueType.Dimension, IsMatrix: true},
					EinTerm: &einsteinTermType{
						ScalarType: Type{Base: targetType.ValueType.Base, Dimension: targetType.ValueType.Dimension},
						Rank:       2,
						Labels:     labels,
						HasLabels:  hasLabels,
					},
				}, nil
			}
			return ExprType{}, fmt.Errorf("matrix indexing expects either [Int, Int] element access or [Index, Index] Einstein term access, got [%s, %s]", indexTypes[0], indexTypes[1])
		default:
			return ExprType{}, fmt.Errorf("cannot index non-indexable value of type %s", targetType.ValueType)
		}
	case ast.FieldAccessExpr:
		if pkgName, symbol, ok := c.flattenQualifiedFunctionName(node); ok {
			if imported, pkgExists := c.importedPackages[pkgName]; pkgExists {
				if signature, fnExists := imported.functions[symbol]; fnExists {
					qualified := c.qualifyImportedSignature(pkgName, signature)
					functionType := qualified.asType()
					c.functionTypes[functionType.FunctionSignature] = qualified
					return ExprType{ValueType: functionType}, nil
				}
			}
		}
		chain, chainOK := flattenFieldAccessChain(node)
		targetType, err := c.checkExpr(scope, node.Target, ctx)
		if err == nil {
			if targetType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if ctx.board != nil && targetType.ValueType == ctx.boardType {
				fieldType, ok := ctx.board[node.Field]
				if !ok {
					return ExprType{}, c.missingFieldError(targetType.ValueType.Name, node.Field, chain, chainOK)
				}
				return ExprType{ValueType: fieldType}, nil
			}
			if targetType.ValueType.IsMatrix {
				switch node.Field {
				case "rows", "cols":
					return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
				default:
					return ExprType{}, missingTypeFieldError(fmt.Sprint(targetType.ValueType), node.Field, chain, chainOK)
				}
			}
			recordDecl, ok := c.lookupRecord(targetType.ValueType.Name)
			if !ok {
				if owner, _, qualified := splitQualifiedTypeName(targetType.ValueType.Name); qualified {
					if _, imported := c.importedPackages[owner]; !imported {
						return ExprType{}, fmt.Errorf("import %s to read the fields of %s", owner, targetType.ValueType.Name)
					}
				}
			}
			if !ok || targetType.ValueType.IsArray || targetType.ValueType.Base != "" {
				if !chainOK || strings.Count(chain, ".") < 2 {
					return ExprType{}, missingTypeFieldError(fmt.Sprint(targetType.ValueType), node.Field, chain, chainOK)
				}
				msg := fmt.Sprintf("type '%s' has no field '%s'", targetType.ValueType, node.Field)
				if chainOK {
					msg += fmt.Sprintf("\nwhile resolving '%s'\n'%s' has type %s, which has no fields", chain, chainParentPath(chain), targetType.ValueType)
				}
				return ExprType{}, errors.New(msg)
			}
			fieldType, ok := recordDecl.fields[node.Field]
			if !ok {
				return ExprType{}, c.missingFieldError(targetType.ValueType.Name, node.Field, chain, chainOK)
			}
			if pkgName, _, qualified := splitQualifiedTypeName(targetType.ValueType.Name); qualified {
				fieldType = c.qualifyImportedType(pkgName, fieldType)
			}
			return ExprType{ValueType: fieldType}, nil
		}
		if chainOK && strings.Count(chain, ".") >= 2 {
			if enumName, ok := c.flattenEnumTypeName(node.Target); ok {
				if _, enumExists := c.lookupEnum(enumName); !enumExists {
					root := chainRoot(chain)
					return ExprType{}, fmt.Errorf("unknown name '%s'\nwhile resolving '%s'", root, chain)
				}
			} else {
				root := chainRoot(chain)
				return ExprType{}, fmt.Errorf("unknown name '%s'\nwhile resolving '%s'", root, chain)
			}
		}
		if identifier, ok := node.Target.(ast.IdentifierExpr); ok {
			if enumDecl, enumExists := c.lookupEnum(identifier.Name); enumExists {
				variant, variantExists := enumDecl.variants[node.Field]
				if !variantExists {
					return ExprType{}, fmt.Errorf("enum '%s' has no variant '%s'", identifier.Name, node.Field)
				}
				if variant.payload != nil {
					return ExprType{ValueType: c.variantConstructorType(identifier.Name, *variant.payload)}, nil
				}
				return ExprType{ValueType: Type{Name: identifier.Name}}, nil
			}
		}
		if enumName, ok := c.flattenEnumTypeName(node.Target); ok {
			enumDecl, enumExists := c.lookupEnum(enumName)
			if enumExists {
				variant, variantExists := enumDecl.variants[node.Field]
				if !variantExists {
					return ExprType{}, fmt.Errorf("enum '%s' has no variant '%s'", enumName, node.Field)
				}
				if variant.payload != nil {
					return ExprType{ValueType: c.variantConstructorType(enumName, *variant.payload)}, nil
				}
				return ExprType{ValueType: Type{Name: enumName}}, nil
			}
			if c.isKnownTypeName(enumName) {
				return ExprType{}, fmt.Errorf("type '%s' is not an enum", enumName)
			}
			return ExprType{}, fmt.Errorf("unknown enum type: %s", enumName)
		}
		return ExprType{}, err
	case ast.ParenExpr:
		return c.checkExprWithExpected(scope, node.Inner, ctx, c.optionExpected(expected))
	case ast.BinaryExpr:
		if isComparisonOperator(node.Operator) {
			if leftBinary, ok := node.Left.(ast.BinaryExpr); ok && isComparisonOperator(leftBinary.Operator) {
				return ExprType{}, fmt.Errorf("chained comparisons are not supported")
			}
			if rightBinary, ok := node.Right.(ast.BinaryExpr); ok && isComparisonOperator(rightBinary.Operator) {
				return ExprType{}, fmt.Errorf("chained comparisons are not supported")
			}
		}
		leftType, rightType, err := c.checkBinaryOperands(scope, node, ctx)
		if err != nil {
			return ExprType{}, err
		}
		if leftType.Fallible || rightType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if leftType.EinTerm != nil || rightType.EinTerm != nil {
			return c.checkEinsteinBinaryExpr(node, leftType, rightType)
		}
		resultType, err := c.checkBinaryExpr(node.Operator, leftType.ValueType, rightType.ValueType)
		if err != nil {
			return ExprType{}, err
		}
		if node.Operator == "%" {
			if divisor, ok := staticIntegerValue(node.Right); ok && divisor == 0 {
				return ExprType{}, fmt.Errorf("modulo by zero")
			}
		}
		return ExprType{ValueType: resultType}, nil
	case ast.UnaryExpr:
		operandType, err := c.checkExpr(scope, node.Operand, ctx)
		if err != nil {
			return ExprType{}, err
		}
		if operandType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		switch node.Operator {
		case "not":
			if operandType.ValueType != (Type{Base: BaseTypeBool}) {
				return ExprType{}, fmt.Errorf("operator 'not' requires Bool operand")
			}
			return ExprType{ValueType: Type{Base: BaseTypeBool}}, nil
		case "-":
			if !isRealNumericScalar(operandType.ValueType) {
				return ExprType{}, fmt.Errorf("operator '-' requires Int or Float operand")
			}
			result := operandType.ValueType
			if result.Base != "" {
				result.Name = ""
			}
			return ExprType{ValueType: result}, nil
		default:
			return ExprType{}, fmt.Errorf("unsupported unary operator %q", node.Operator)
		}
	case ast.RangeExpr:
		if node.Start != nil {
			startType, err := c.checkExpr(scope, node.Start, ctx)
			if err != nil {
				return ExprType{}, err
			}
			if startType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if startType.ValueType != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("range start must be Int, got %s", startType.ValueType)
			}
		}
		if node.End != nil {
			endType, err := c.checkExpr(scope, node.End, ctx)
			if err != nil {
				return ExprType{}, err
			}
			if endType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if endType.ValueType != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("range end must be Int, got %s", endType.ValueType)
			}
		}
		if node.Step != nil {
			if node.Start == nil || node.End == nil {
				return ExprType{}, fmt.Errorf("open-ended stepped ranges are not supported in M0")
			}
			stepType, err := c.checkExpr(scope, node.Step, ctx)
			if err != nil {
				return ExprType{}, err
			}
			if stepType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if stepType.ValueType != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("range step must be Int, got %s", stepType.ValueType)
			}
			if stepValue, ok := staticIntegerValue(node.Step); ok && stepValue <= 0 {
				return ExprType{}, fmt.Errorf("range step must be positive, got %d", stepValue)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeRange}}, nil
	case ast.PropagateExpr:
		innerType, err := c.checkExpr(scope, node.Inner, ctx)
		if err != nil {
			return ExprType{}, err
		}
		if !innerType.Fallible {
			return ExprType{}, fmt.Errorf("operator '?' requires fallible expression")
		}
		if !ctx.isFallible {
			if ctx.inFlow {
				return ExprType{}, fmt.Errorf("error propagation with '?' requires a fallible FLOW result contract; handle the error with match or use '!'")
			}
			return ExprType{}, fmt.Errorf("cannot use '?' in infallible function")
		}
		return ExprType{ValueType: innerType.ValueType}, nil
	case ast.UnwrapExpr:
		innerType, err := c.checkExpr(scope, node.Inner, ctx)
		if err != nil {
			return ExprType{}, err
		}
		if !innerType.Fallible {
			return ExprType{}, fmt.Errorf("operator '!' requires fallible expression")
		}
		return ExprType{ValueType: innerType.ValueType}, nil
	case ast.SwitchExpr:
		return c.checkSwitchExpr(scope, node, ctx, c.optionExpected(expected))
	case ast.MatchExpr:
		return c.checkEnumMatchExpr(scope, node, ctx, c.optionExpected(expected))
	case ast.IfExpr:
		return c.checkIfExpr(scope, node, ctx, c.optionExpected(expected))
	case ast.BatchExpr:
		return c.checkBatchExpr(scope, node, ctx)
	case ast.UtilityWhenExpr:
		return c.checkUtilityWhenExpr(scope, node, ctx)
	default:
		return ExprType{}, fmt.Errorf("unsupported expression %T", expr)
	}
}

func (c checker) checkFunctionExpr(outer *scope, expr ast.FunctionExpr, parent functionContext) (ExprType, error) {
	parameters := make([]Type, 0, len(expr.Parameters))
	bodyScope := newScope(c.packageScope)
	parameterNames := make(map[string]struct{}, len(expr.Parameters))
	for _, parameter := range expr.Parameters {
		if _, exists := parameterNames[parameter.Name]; exists {
			return ExprType{}, fmt.Errorf("duplicate parameter '%s'", parameter.Name)
		}
		parameterType, err := c.resolveNonReturnType(parameter.Type)
		if err != nil {
			return ExprType{}, fmt.Errorf("anonymous function parameter %s: %w", parameter.Name, err)
		}
		parameterNames[parameter.Name] = struct{}{}
		parameters = append(parameters, parameterType)
		bodyScope.define(parameter.Name, parameterType, false)
	}

	captureNames := make(map[string]struct{}, len(expr.Captures))
	for _, capture := range expr.Captures {
		if _, exists := captureNames[capture.Name]; exists {
			return ExprType{}, fmt.Errorf("duplicate capture '%s'", capture.Name)
		}
		if _, exists := parameterNames[capture.Name]; exists {
			return ExprType{}, fmt.Errorf("capture '%s' conflicts with parameter '%s'", capture.Name, capture.Name)
		}
		capturedType, err := c.checkExpr(outer, capture.Value, parent)
		if err != nil {
			return ExprType{}, fmt.Errorf("capture '%s': %w", capture.Name, err)
		}
		if capturedType.Fallible {
			return ExprType{}, fmt.Errorf("capture '%s': %s", capture.Name, unhandledFallibleMessage(capture.Value))
		}
		if capturedType.ValueType.Base == BaseTypeVoid {
			return ExprType{}, fmt.Errorf("capture '%s': Void result cannot be used as a value", capture.Name)
		}
		captureNames[capture.Name] = struct{}{}
		bodyScope.defineCapture(capture.Name, capturedType.ValueType)
	}

	returnType, err := c.resolveReturnType(expr.ReturnType)
	if err != nil {
		return ExprType{}, fmt.Errorf("anonymous function return type: %w", err)
	}
	if expr.IsFallible {
		if expr.ErrorType == nil {
			return ExprType{}, fmt.Errorf("fallible anonymous function must specify Error")
		}
		errorType, err := c.resolveNonReturnType(*expr.ErrorType)
		if err != nil {
			return ExprType{}, err
		}
		if errorType != (Type{Base: BaseTypeError}) {
			return ExprType{}, fmt.Errorf("fallible anonymous function must use Error")
		}
	}

	name := parent.name + " anonymous function"
	anonymousCtx := parent
	anonymousCtx.name = name
	anonymousCtx.returnType = returnType
	anonymousCtx.isFallible = expr.IsFallible
	anonymousCtx.outerLocalScope = outer
	anonymousCtx.inFlow = false
	anonymousCtx.inState = false
	anonymousCtx.states = nil
	anonymousCtx.board = nil
	anonymousCtx.yieldType = nil
	hasReturn, err := c.checkBlock(bodyScope, expr.Body, anonymousCtx)
	if err != nil {
		return ExprType{}, err
	}
	if returnType.Base != BaseTypeVoid && !hasReturn {
		return ExprType{}, fmt.Errorf("function %s: missing return statement", name)
	}

	signature := functionSignature{parameters: parameters, returnType: returnType, isFallible: expr.IsFallible}
	c.functionTypes[signature.String()] = signature
	return ExprType{ValueType: signature.asType()}, nil
}

func (c checker) checkUtilityWhenExpr(scope *scope, expr ast.UtilityWhenExpr, ctx functionContext) (ExprType, error) {
	if expr.EnumTarget != nil {
		return c.checkEnumTargetedUtilityWhenExpr(scope, expr, ctx)
	}
	if expr.ControllerBound && !ctx.inState {
		return ExprType{}, fmt.Errorf("when policy is only valid inside flow state bodies; outside flows use switch or when utility")
	}

	hysteresisType, err := c.checkExpr(scope, expr.Policy.Hysteresis, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("utility when policy hysteresis: %w", err)
	}
	if hysteresisType.Fallible {
		return ExprType{}, fmt.Errorf("utility when policy hysteresis: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if hysteresisType.ValueType != (Type{Base: BaseTypeInt}) {
		return ExprType{}, fmt.Errorf("utility when policy hysteresis must be Int")
	}

	minCommitType, err := c.checkExpr(scope, expr.Policy.MinCommit, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("utility when policy min_commit: %w", err)
	}
	if minCommitType.Fallible {
		return ExprType{}, fmt.Errorf("utility when policy min_commit: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if minCommitType.ValueType != (Type{Base: BaseTypeInt}) {
		return ExprType{}, fmt.Errorf("utility when policy min_commit must be Int")
	}

	if expr.Else == nil {
		return ExprType{}, fmt.Errorf("utility when requires else arm")
	}
	if len(expr.Cases) == 0 {
		return ExprType{}, fmt.Errorf("utility when requires at least one scored candidate")
	}

	var resultType Type
	hasResultType := false
	for idx, whenCase := range expr.Cases {
		conditionType, err := c.checkExpr(scope, whenCase.Condition, ctx)
		if err != nil {
			return ExprType{}, fmt.Errorf("utility when case %d condition: %w", idx+1, err)
		}
		if conditionType.Fallible {
			return ExprType{}, fmt.Errorf("utility when case %d condition: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", idx+1)
		}
		if conditionType.ValueType != (Type{Base: BaseTypeBool}) {
			return ExprType{}, fmt.Errorf("utility when case condition must be Bool")
		}

		scoreType, err := c.checkExpr(scope, whenCase.Score, ctx)
		if err != nil {
			return ExprType{}, fmt.Errorf("utility when case %d score: %w", idx+1, err)
		}
		if scoreType.Fallible {
			return ExprType{}, fmt.Errorf("utility when case %d score: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", idx+1)
		}
		if scoreType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("utility when case score must be Int")
		}

		valueType, err := c.checkExpr(scope, whenCase.Value, ctx)
		if err != nil {
			return ExprType{}, fmt.Errorf("utility when case %d value: %w", idx+1, err)
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("utility when case %d value: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", idx+1)
		}
		if !hasResultType {
			resultType = valueType.ValueType
			hasResultType = true
			continue
		}
		if ok, joinErr := joinArmTypes(&resultType, valueType.ValueType); joinErr != nil {
			return ExprType{}, joinErr
		} else if !ok {
			return ExprType{}, fmt.Errorf("utility when result arms must have matching types")
		}
	}

	elseType, err := c.checkExpr(scope, expr.Else, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("utility when else: %w", err)
	}
	if elseType.Fallible {
		return ExprType{}, fmt.Errorf("utility when else: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !hasResultType {
		return ExprType{ValueType: elseType.ValueType}, nil
	}
	if ok, joinErr := joinArmTypes(&resultType, elseType.ValueType); joinErr != nil {
		return ExprType{}, joinErr
	} else if !ok {
		return ExprType{}, fmt.Errorf("utility when result arms must have matching types")
	}
	return ExprType{ValueType: resultType}, nil
}

func (c checker) checkEnumTargetedUtilityWhenExpr(scope *scope, expr ast.UtilityWhenExpr, ctx functionContext) (ExprType, error) {
	if expr.ControllerBound {
		return ExprType{}, fmt.Errorf("when utility target cannot be used with when policy")
	}
	targetType, err := c.resolveNonReturnType(*expr.EnumTarget)
	if err != nil {
		return ExprType{}, fmt.Errorf("when utility target must be an enum type")
	}
	if targetType.IsArray || targetType.Name == "" {
		return ExprType{}, fmt.Errorf("when utility target must be an enum type")
	}
	enumDecl, ok := c.lookupEnum(targetType.Name)
	if !ok {
		return ExprType{}, fmt.Errorf("when utility target must be an enum type")
	}

	hysteresisType, err := c.checkExpr(scope, expr.Policy.Hysteresis, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("utility when policy hysteresis: %w", err)
	}
	if hysteresisType.Fallible {
		return ExprType{}, fmt.Errorf("utility when policy hysteresis: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if hysteresisType.ValueType != (Type{Base: BaseTypeInt}) {
		return ExprType{}, fmt.Errorf("utility when policy hysteresis must be Int")
	}
	minCommitType, err := c.checkExpr(scope, expr.Policy.MinCommit, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("utility when policy min_commit: %w", err)
	}
	if minCommitType.Fallible {
		return ExprType{}, fmt.Errorf("utility when policy min_commit: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if minCommitType.ValueType != (Type{Base: BaseTypeInt}) {
		return ExprType{}, fmt.Errorf("utility when policy min_commit must be Int")
	}

	if expr.Else == nil {
		return ExprType{}, fmt.Errorf("enum utility selection requires else fallback")
	}
	if len(expr.Cases) == 0 {
		return ExprType{}, fmt.Errorf("enum utility selection requires at least one scored candidate")
	}

	for idx, whenCase := range expr.Cases {
		conditionType, err := c.checkExpr(scope, whenCase.Condition, ctx)
		if err != nil {
			return ExprType{}, fmt.Errorf("utility when case %d condition: %w", idx+1, err)
		}
		if conditionType.Fallible {
			return ExprType{}, fmt.Errorf("utility when case %d condition: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", idx+1)
		}
		if conditionType.ValueType != (Type{Base: BaseTypeBool}) {
			return ExprType{}, fmt.Errorf("utility case condition must be Bool")
		}

		scoreType, err := c.checkExpr(scope, whenCase.Score, ctx)
		if err != nil {
			return ExprType{}, fmt.Errorf("utility when case %d score: %w", idx+1, err)
		}
		if scoreType.Fallible {
			return ExprType{}, fmt.Errorf("utility when case %d score: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", idx+1)
		}
		if scoreType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("utility score must be Int")
		}

		if err := c.checkEnumUtilityVariantCandidate(scope, ctx, targetType.Name, enumDecl, whenCase.Value, "case"); err != nil {
			return ExprType{}, err
		}
	}

	if err := c.checkEnumUtilityVariantCandidate(scope, ctx, targetType.Name, enumDecl, expr.Else, "else"); err != nil {
		return ExprType{}, err
	}
	return ExprType{ValueType: targetType}, nil
}

func (c checker) checkEnumUtilityVariantCandidate(scope *scope, ctx functionContext, targetEnum string, enumDecl enumInfo, expr ast.Expr, arm string) error {
	if isOptionTypeName(targetEnum) {
		return c.checkOptionUtilityCandidate(scope, ctx, Type{Name: targetEnum}, expr, arm)
	}
	candidateExpr := expr
	var payloadArgs []ast.Expr
	isConstruction := false
	if call, ok := expr.(ast.CallExpr); ok {
		candidateExpr = call.Callee
		payloadArgs = call.Arguments
		isConstruction = true
	}
	field, ok := candidateExpr.(ast.FieldAccessExpr)
	if !ok {
		return fmt.Errorf("utility enum cases must use qualified variants, e.g. %s.%s", targetEnum, firstEnumVariantName(enumDecl))
	}
	enumName, variantName, ok := flattenEnumValueExpr(field)
	if !ok {
		return fmt.Errorf("utility enum cases must use qualified variants, e.g. %s.%s", targetEnum, firstEnumVariantName(enumDecl))
	}
	variant, exists := enumDecl.variants[variantName]
	if enumName != targetEnum {
		return fmt.Errorf("utility %s for %s cannot return %s.%s", arm, targetEnum, enumName, variantName)
	}
	if !exists {
		return fmt.Errorf("enum '%s' has no variant '%s'", targetEnum, variantName)
	}
	qualifiedVariant := fmt.Sprintf("%s.%s", targetEnum, variantName)
	if variant.payload == nil {
		if isConstruction && len(payloadArgs) != 0 {
			return fmt.Errorf("enum variant %s does not accept a payload", qualifiedVariant)
		}
		if isConstruction && len(payloadArgs) == 0 {
			return fmt.Errorf("enum variant %s does not accept a payload", qualifiedVariant)
		}
		return nil
	}
	if !isConstruction {
		return fmt.Errorf("enum variant %s requires a payload", qualifiedVariant)
	}
	if len(payloadArgs) != 1 {
		return fmt.Errorf("enum variant %s requires a payload", qualifiedVariant)
	}
	payloadType, err := c.checkExpr(scope, payloadArgs[0], ctx)
	if err != nil {
		return err
	}
	if payloadType.Fallible {
		return fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !isAssignable(payloadType.ValueType, *variant.payload) {
		return fmt.Errorf("payload for %s must be %s", qualifiedVariant, *variant.payload)
	}
	return nil
}

func firstEnumVariantName(enumDecl enumInfo) string {
	for name := range enumDecl.variants {
		return name
	}
	return "Variant"
}

func (c checker) checkBatchExpr(scope *scope, expr ast.BatchExpr, ctx functionContext) (ExprType, error) {
	inputType, err := c.checkExpr(scope, expr.Input, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("batch input: %w", err)
	}
	if inputType.Fallible {
		return ExprType{}, fmt.Errorf("batch input: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !inputType.ValueType.IsArray {
		return ExprType{}, fmt.Errorf("batch input must be an array, got %s", inputType.ValueType)
	}

	if len(expr.Body.Statements) == 0 {
		return ExprType{}, fmt.Errorf("batch body must end with 'return <expr>'")
	}
	for idx, statement := range expr.Body.Statements[:len(expr.Body.Statements)-1] {
		if containsReturnStmt(statement) {
			return ExprType{}, fmt.Errorf("batch body must have exactly one return statement at the end (found early return at statement %d)", idx+1)
		}
	}

	returnStmt, ok := expr.Body.Statements[len(expr.Body.Statements)-1].(ast.ReturnStmt)
	if !ok || returnStmt.Value == nil {
		return ExprType{}, fmt.Errorf("batch body must end with 'return <expr>'")
	}

	itemType := inputType.ValueType
	itemType = peelArrayType(itemType)
	batchScope := newScope(scope)
	batchScope.define(expr.ItemName, itemType, false)

	bodyStatements := expr.Body.Statements[:len(expr.Body.Statements)-1]
	for _, statement := range bodyStatements {
		if _, err := c.checkStmt(batchScope, statement, ctx); err != nil {
			return ExprType{}, err
		}
	}

	resultType, err := c.checkExpr(batchScope, returnStmt.Value, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("batch return: %w", err)
	}
	if resultType.Fallible {
		return ExprType{}, fmt.Errorf("batch return: return value must not be fallible; handle it with '?', '!', or match")
	}
	if resultType.ValueType.Base == BaseTypeVoid {
		return ExprType{}, fmt.Errorf("batch return: Void result cannot be used as a value")
	}

	outputType := resultType.ValueType
	outputType = withArrayDepth(outputType, outputType.ArrayDepth+1)
	return ExprType{ValueType: outputType}, nil
}

func containsReturnStmt(stmt ast.Stmt) bool {
	switch node := stmt.(type) {
	case ast.ReturnStmt:
		return true
	case ast.IfStmt:
		if containsReturnInBlock(node.ThenBody) {
			return true
		}
		return node.ElseBody != nil && containsReturnInBlock(*node.ElseBody)
	case ast.ForStmt:
		return containsReturnInBlock(node.Body)
	case ast.WhileStmt:
		return containsReturnInBlock(node.Body)
	case ast.MatchStmt:
		return containsReturnInBlock(node.OkBody) || containsReturnInBlock(node.ErrBody)
	default:
		return false
	}
}

func containsReturnInBlock(block ast.Block) bool {
	for _, statement := range block.Statements {
		if containsReturnStmt(statement) {
			return true
		}
	}
	return false
}

func staticIntegerValue(expr ast.Expr) (int64, bool) {
	switch node := expr.(type) {
	case ast.IntegerLiteral:
		if !node.Dimension.IsDimensionless() {
			return 0, false
		}
		value, err := strconv.ParseInt(node.Value, 10, 64)
		if err != nil {
			return 0, false
		}
		return value, true
	case ast.ParenExpr:
		return staticIntegerValue(node.Inner)
	case ast.UnaryExpr:
		if node.Operator != "-" {
			return 0, false
		}
		value, ok := staticIntegerValue(node.Operand)
		if !ok {
			return 0, false
		}
		return -value, true
	case ast.BinaryExpr:
		left, ok := staticIntegerValue(node.Left)
		if !ok {
			return 0, false
		}
		right, ok := staticIntegerValue(node.Right)
		if !ok {
			return 0, false
		}
		switch node.Operator {
		case "+":
			return left + right, true
		case "-":
			return left - right, true
		case "*":
			return left * right, true
		case "/":
			if right == 0 {
				return 0, false
			}
			return left / right, true
		case "%":
			if right == 0 {
				return 0, false
			}
			remainder := left % right
			if remainder < 0 {
				if right > 0 {
					remainder += right
				} else {
					remainder -= right
				}
			}
			return remainder, true
		}
	}
	return 0, false
}

type constantKind uint8

const (
	constantInvalid constantKind = iota
	constantBool
	constantInt
	constantFloat
	constantString
	constantArray
	constantRecord
)

type constantValue struct {
	kind    constantKind
	boolean bool
	integer int64
	real    float64
	text    string
	length  int
	dim     dimension.Dimension
	fields  map[string]constantValue
}

// evalConstantExpr is deliberately a small proof evaluator, not a second Oct
// runtime. Its callers type check before evaluating.
func (c checker) evalConstantExpr(scope *scope, expr ast.Expr) (constantValue, bool) {
	switch node := expr.(type) {
	case ast.BoolLiteral:
		return constantValue{kind: constantBool, boolean: node.Value}, true
	case ast.IntegerLiteral:
		value, err := strconv.ParseInt(node.Value, 10, 64)
		return constantValue{kind: constantInt, integer: value, dim: node.Dimension}, err == nil
	case ast.FloatLiteral:
		value, err := strconv.ParseFloat(node.Value, 64)
		return constantValue{kind: constantFloat, real: value, dim: node.Dimension}, err == nil
	case ast.StringLiteralExpr:
		return constantValue{kind: constantString, text: node.Value}, true
	case ast.ArrayLiteralExpr:
		length, known, fill := staticLiteralLength(node.Elements)
		if !known || fill {
			return constantValue{}, false
		}
		return constantValue{kind: constantArray, length: int(length)}, true
	case ast.IdentifierExpr:
		return scope.lookupConstant(node.Name)
	case ast.RecordLiteralExpr:
		record, ok := c.lookupRecord(node.TypeName)
		if !ok || record.isTable {
			return constantValue{}, false
		}
		fields := make(map[string]constantValue, len(node.Fields))
		for _, field := range node.Fields {
			value, known := c.evalConstantExpr(scope, field.Value)
			if !known {
				return constantValue{}, false
			}
			fields[field.Name] = conformConstant(value, record.fields[field.Name])
		}
		return constantValue{kind: constantRecord, fields: fields}, true
	case ast.FieldAccessExpr:
		target, ok := c.evalConstantExpr(scope, node.Target)
		if !ok || target.kind != constantRecord {
			return constantValue{}, false
		}
		field, found := target.fields[node.Field]
		return field, found
	case ast.ParenExpr:
		return c.evalConstantExpr(scope, node.Inner)
	case ast.UnaryExpr:
		value, ok := c.evalConstantExpr(scope, node.Operand)
		if !ok {
			return constantValue{}, false
		}
		switch node.Operator {
		case "not":
			if value.kind != constantBool {
				return constantValue{}, false
			}
			return constantValue{kind: constantBool, boolean: !value.boolean}, true
		case "-":
			if value.kind == constantFloat {
				return constantValue{kind: constantFloat, real: -value.real, dim: value.dim}, true
			}
			if value.kind != constantInt {
				return constantValue{}, false
			}
			return constantValue{kind: constantInt, integer: -value.integer, dim: value.dim}, true
		default:
			return constantValue{}, false
		}
	case ast.BinaryExpr:
		left, leftOK := c.evalConstantExpr(scope, node.Left)
		right, rightOK := c.evalConstantExpr(scope, node.Right)
		if !leftOK || !rightOK {
			return constantValue{}, false
		}
		if left.kind == constantBool && right.kind == constantBool {
			switch node.Operator {
			case "and":
				return constantValue{kind: constantBool, boolean: left.boolean && right.boolean}, true
			case "or":
				return constantValue{kind: constantBool, boolean: left.boolean || right.boolean}, true
			case "==":
				return constantValue{kind: constantBool, boolean: left.boolean == right.boolean}, true
			case "!=":
				return constantValue{kind: constantBool, boolean: left.boolean != right.boolean}, true
			}
		}
		resultDim := left.dim
		switch node.Operator {
		case "*":
			resultDim = left.dim.Multiply(right.dim)
		case "/":
			resultDim = left.dim.Divide(right.dim)
			if !resultDim.IsDimensionless() && left.kind == constantInt && right.kind == constantInt {
				left = conformConstant(left, Type{Base: BaseTypeFloat})
			}
		}
		if left.kind == constantInt && right.kind == constantInt {
			switch node.Operator {
			case "+":
				return constantValue{kind: constantInt, integer: left.integer + right.integer, dim: resultDim}, true
			case "-":
				return constantValue{kind: constantInt, integer: left.integer - right.integer, dim: resultDim}, true
			case "*":
				return constantValue{kind: constantInt, integer: left.integer * right.integer, dim: resultDim}, true
			case "/":
				if right.integer != 0 {
					return constantValue{kind: constantInt, integer: left.integer / right.integer, dim: resultDim}, true
				}
			case "%":
				if right.integer != 0 {
					remainder := left.integer % right.integer
					if remainder < 0 && right.integer > 0 {
						remainder += right.integer
					} else if remainder < 0 {
						remainder -= right.integer
					}
					return constantValue{kind: constantInt, integer: remainder}, true
				}
			case "==":
				return constantValue{kind: constantBool, boolean: left.integer == right.integer}, true
			case "!=":
				return constantValue{kind: constantBool, boolean: left.integer != right.integer}, true
			case "<":
				return constantValue{kind: constantBool, boolean: left.integer < right.integer}, true
			case "<=":
				return constantValue{kind: constantBool, boolean: left.integer <= right.integer}, true
			case ">":
				return constantValue{kind: constantBool, boolean: left.integer > right.integer}, true
			case ">=":
				return constantValue{kind: constantBool, boolean: left.integer >= right.integer}, true
			}
		}
		if (left.kind == constantInt || left.kind == constantFloat) && (right.kind == constantInt || right.kind == constantFloat) {
			leftReal, rightReal := left.real, right.real
			if left.kind == constantInt {
				leftReal = float64(left.integer)
			}
			if right.kind == constantInt {
				rightReal = float64(right.integer)
			}
			switch node.Operator {
			case "+":
				return constantValue{kind: constantFloat, real: leftReal + rightReal, dim: resultDim}, true
			case "-":
				return constantValue{kind: constantFloat, real: leftReal - rightReal, dim: resultDim}, true
			case "*":
				return constantValue{kind: constantFloat, real: leftReal * rightReal, dim: resultDim}, true
			case "/":
				if rightReal != 0 {
					return constantValue{kind: constantFloat, real: leftReal / rightReal, dim: resultDim}, true
				}
			case "==":
				return constantValue{kind: constantBool, boolean: leftReal == rightReal}, true
			case "!=":
				return constantValue{kind: constantBool, boolean: leftReal != rightReal}, true
			case "<":
				return constantValue{kind: constantBool, boolean: leftReal < rightReal}, true
			case "<=":
				return constantValue{kind: constantBool, boolean: leftReal <= rightReal}, true
			case ">":
				return constantValue{kind: constantBool, boolean: leftReal > rightReal}, true
			case ">=":
				return constantValue{kind: constantBool, boolean: leftReal >= rightReal}, true
			}
		}
		if left.kind == constantString && right.kind == constantString {
			switch node.Operator {
			case "+":
				return constantValue{kind: constantString, text: left.text + right.text}, true
			case "==":
				return constantValue{kind: constantBool, boolean: left.text == right.text}, true
			case "!=":
				return constantValue{kind: constantBool, boolean: left.text != right.text}, true
			}
		}
		return constantValue{}, false
	case ast.CallExpr:
		callee, ok := flattenDirectCallName(node.Callee)
		if !ok || callee != "Len" || len(node.Arguments) != 1 {
			return constantValue{}, false
		}
		value, ok := c.evalConstantExpr(scope, node.Arguments[0])
		if !ok || value.kind != constantArray {
			return constantValue{}, false
		}
		return constantValue{kind: constantInt, integer: int64(value.length)}, true
	default:
		return constantValue{}, false
	}
}

func formatRequirementExpr(expr ast.Expr) string {
	switch node := expr.(type) {
	case ast.BoolLiteral:
		if node.Value {
			return "true"
		}
		return "false"
	case ast.IntegerLiteral:
		return node.Value
	case ast.FloatLiteral:
		return node.Value
	case ast.StringLiteralExpr:
		return strconv.Quote(node.Value)
	case ast.IdentifierExpr:
		return node.Name
	case ast.FieldAccessExpr:
		return formatRequirementExpr(node.Target) + "." + node.Field
	case ast.ParenExpr:
		return "(" + formatRequirementExpr(node.Inner) + ")"
	case ast.UnaryExpr:
		return node.Operator + " " + formatRequirementExpr(node.Operand)
	case ast.BinaryExpr:
		return formatRequirementExpr(node.Left) + " " + node.Operator + " " + formatRequirementExpr(node.Right)
	case ast.CallExpr:
		callee, _ := flattenDirectCallName(node.Callee)
		parts := make([]string, 0, len(node.Arguments))
		for _, argument := range node.Arguments {
			parts = append(parts, formatRequirementExpr(argument))
		}
		return callee + "(" + strings.Join(parts, ", ") + ")"
	case ast.ArrayLiteralExpr:
		if length, known, fill := staticLiteralLength(node.Elements); known && !fill {
			return fmt.Sprintf("array literal with %d elements", length)
		}
		return "array literal"
	default:
		return "<requirement>"
	}
}

// checkBinaryOperands types the two operands of a binary operator. The
// operands of a comparison are checked as a pair, so that ordering an option
// against `Option.None` is reported as what it is, an ordering of options.
func (c checker) checkBinaryOperands(scope *scope, node ast.BinaryExpr, ctx functionContext) (ExprType, ExprType, error) {
	if isComparisonOperator(node.Operator) {
		return c.checkComparedPair(scope, node.Left, node.Right, ctx)
	}
	leftType, err := c.checkExpr(scope, node.Left, ctx)
	if err != nil {
		return ExprType{}, ExprType{}, err
	}
	rightType, err := c.checkExpr(scope, node.Right, ctx)
	return leftType, rightType, err
}

// checkComparedPair types two expressions that are compared with each other,
// by a comparison operator or Assert.Equal. The two are values of one type, so an
// `Option.None` or `Option.Some(value)` on one side is the option type of the
// other side.
func (c checker) checkComparedPair(scope *scope, left ast.Expr, right ast.Expr, ctx functionContext) (ExprType, ExprType, error) {
	if isUntypedOptionConstruction(left) && !isUntypedOptionConstruction(right) {
		rightType, err := c.checkExpr(scope, right, ctx)
		if err != nil {
			return ExprType{}, ExprType{}, err
		}
		leftType, err := c.checkExprWithExpected(scope, left, ctx, c.optionExpected(&rightType.ValueType))
		return leftType, rightType, err
	}
	leftType, err := c.checkExpr(scope, left, ctx)
	if err != nil {
		return ExprType{}, ExprType{}, err
	}
	var rightExpected *Type
	if isUntypedOptionConstruction(right) {
		rightExpected = c.optionExpected(&leftType.ValueType)
	}
	rightType, err := c.checkExprWithExpected(scope, right, ctx, rightExpected)
	return leftType, rightType, err
}

func (c checker) checkIfExpr(scope *scope, expr ast.IfExpr, ctx functionContext, expected *Type) (ExprType, error) {
	conditionType, err := c.checkExpr(scope, expr.Condition, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("if expression condition: %w", err)
	}
	if conditionType.Fallible {
		return ExprType{}, fmt.Errorf("if expression condition: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if conditionType.ValueType != (Type{Base: BaseTypeBool}) {
		return ExprType{}, fmt.Errorf("if expression condition must be Bool, got %s", conditionType.ValueType)
	}

	thenType, err := c.checkExprWithExpected(scope, expr.ThenExpr, ctx, expected)
	if err != nil {
		return ExprType{}, fmt.Errorf("if expression then branch: %w", err)
	}
	elseType, err := c.checkExprWithExpected(scope, expr.ElseExpr, ctx, expected)
	if err != nil {
		return ExprType{}, fmt.Errorf("if expression else branch: %w", err)
	}

	if thenType.ValueType != elseType.ValueType || thenType.Fallible != elseType.Fallible {
		return ExprType{}, fmt.Errorf(
			"if expression branches must have matching types, got %s%s and %s%s",
			thenType.ValueType,
			fallibilitySuffix(thenType.Fallible),
			elseType.ValueType,
			fallibilitySuffix(elseType.Fallible),
		)
	}
	return thenType, nil
}

func fallibilitySuffix(fallible bool) string {
	if fallible {
		return "!"
	}
	return ""
}

func (c checker) checkSwitchExpr(scope *scope, expr ast.SwitchExpr, ctx functionContext, expected *Type) (ExprType, error) {
	if expr.Subject == nil {
		return c.checkConditionSwitchExpr(scope, expr, ctx, expected)
	}

	subjectType, err := c.checkExpr(scope, expr.Subject, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("switch subject: %w", err)
	}
	if subjectType.Fallible {
		return ExprType{}, fmt.Errorf("switch subject: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !isSwitchSubjectTypeSupported(c, subjectType.ValueType) {
		return ExprType{}, fmt.Errorf("switch subject type %s is not supported", subjectType.ValueType)
	}

	subjectEnum, isEnumSubject := c.lookupEnum(subjectType.ValueType.Name)
	var resultType Type
	hasResultType := false
	seenLabels := make(map[string]struct{}, len(expr.Cases))
	seenEnumVariants := make(map[string]struct{}, len(expr.Cases))
	enumCaseCount := 0
	nonEnumCaseCount := 0
	for index, switchCase := range expr.Cases {
		_, isEnumCaseLabel := switchCase.Match.(ast.FieldAccessExpr)
		if isEnumSubject && ((isEnumCaseLabel && nonEnumCaseCount > 0) || (!isEnumCaseLabel && enumCaseCount > 0)) {
			return ExprType{}, fmt.Errorf("mixing enum and non-enum case labels is not allowed")
		}

		caseLabelType, err := c.checkSwitchCaseLabelType(scope, switchCase.Match, ctx, subjectType.ValueType)
		if err != nil {
			return ExprType{}, fmt.Errorf("switch case %d: %w", index+1, err)
		}
		if caseLabelType != subjectType.ValueType {
			return ExprType{}, fmt.Errorf("switch case %d: case type %s does not match subject type %s", index+1, caseLabelType, subjectType.ValueType)
		}
		labelKey, err := switchCaseKey(switchCase.Match)
		if err != nil {
			return ExprType{}, fmt.Errorf("switch case %d: %w", index+1, err)
		}
		if _, exists := seenLabels[labelKey]; exists {
			if isEnumSubject {
				return ExprType{}, fmt.Errorf("switch case %d: duplicate case '%s'", index+1, labelKey)
			}
			return ExprType{}, fmt.Errorf("switch case %d: duplicate case label", index+1)
		}
		seenLabels[labelKey] = struct{}{}
		if enumCaseLabel, ok := switchCase.Match.(ast.FieldAccessExpr); ok {
			enumCaseCount++
			if isEnumSubject {
				if variant, ok := extractEnumVariantName(enumCaseLabel, subjectType.ValueType.Name); ok {
					seenEnumVariants[variant] = struct{}{}
				}
			}
		} else {
			nonEnumCaseCount++
		}

		caseValueType, err := c.checkExprWithExpected(scope, switchCase.Value, ctx, expected)
		if err != nil {
			return ExprType{}, fmt.Errorf("switch case %d: %w", index+1, err)
		}
		if caseValueType.Fallible {
			return ExprType{}, fmt.Errorf("switch case %d: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", index+1)
		}
		if !hasResultType {
			resultType = caseValueType.ValueType
			hasResultType = true
		} else if ok, joinErr := joinArmTypes(&resultType, caseValueType.ValueType); joinErr != nil {
			return ExprType{}, joinErr
		} else if !ok {
			return ExprType{}, fmt.Errorf("switch case %d: result type %s does not match %s", index+1, caseValueType.ValueType, resultType)
		}
	}

	hasElse := expr.Else != nil
	if hasElse {
		elseType, err := c.checkExprWithExpected(scope, expr.Else, ctx, expected)
		if err != nil {
			return ExprType{}, fmt.Errorf("switch else: %w", err)
		}
		if elseType.Fallible {
			return ExprType{}, fmt.Errorf("switch else: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !hasResultType {
			resultType = elseType.ValueType
			return ExprType{ValueType: resultType}, nil
		}
		if ok, joinErr := joinArmTypes(&resultType, elseType.ValueType); joinErr != nil {
			return ExprType{}, joinErr
		} else if !ok {
			return ExprType{}, fmt.Errorf("switch else: result type %s does not match %s", elseType.ValueType, resultType)
		}
		return ExprType{ValueType: resultType}, nil
	}

	if isEnumSubject {
		if !hasAllEnumVariantsCovered(subjectEnum, seenEnumVariants) {
			return ExprType{}, fmt.Errorf("non-exhaustive switch over enum '%s'; missing cases and no else", subjectType.ValueType.Name)
		}
	} else {
		return ExprType{}, fmt.Errorf("switch requires else arm")
	}

	if !hasResultType {
		return ExprType{}, fmt.Errorf("switch must include at least one case or else arm")
	}
	return ExprType{ValueType: resultType}, nil
}

func (c checker) checkEnumMatchExpr(scope *scope, expr ast.MatchExpr, ctx functionContext, expected *Type) (ExprType, error) {
	subjectType, err := c.checkExpr(scope, expr.Subject, ctx)
	if err != nil {
		return ExprType{}, fmt.Errorf("match subject: %w", err)
	}
	if subjectType.Fallible {
		return ExprType{}, fmt.Errorf("match subject: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if subjectType.ValueType.Name == "" {
		return ExprType{}, fmt.Errorf("match subject must be an enum, got %s", subjectType.ValueType)
	}
	enumDecl, exists := c.lookupEnum(subjectType.ValueType.Name)
	if !exists {
		return ExprType{}, fmt.Errorf("match subject must be an enum, got %s", subjectType.ValueType)
	}
	if len(expr.Cases) == 0 {
		return ExprType{}, fmt.Errorf("match must include at least one case")
	}

	seenVariants := make(map[string]struct{}, len(expr.Cases))
	var resultType Type
	hasResultType := false
	for index, matchCase := range expr.Cases {
		if label, ok := matchCase.Label.(ast.FieldAccessExpr); ok {
			enumName, _, valid := flattenEnumValueExpr(label)
			matches := enumName == subjectType.ValueType.Name || (enumName == ast.OptionTypeName && isOptionTypeName(subjectType.ValueType.Name))
			if !valid || !matches {
				return ExprType{}, fmt.Errorf("match case %d: enum label '%s' does not match subject type %s", index+1, enumName, subjectType.ValueType.Name)
			}
		}
		variantInfo, ok := enumDecl.variants[matchCase.Variant]
		if !ok {
			return ExprType{}, fmt.Errorf("match case %d: enum '%s' has no variant '%s'", index+1, subjectType.ValueType.Name, matchCase.Variant)
		}
		if _, duplicate := seenVariants[matchCase.Variant]; duplicate {
			return ExprType{}, fmt.Errorf("match case %d: duplicate case '%s.%s'", index+1, subjectType.ValueType.Name, matchCase.Variant)
		}
		seenVariants[matchCase.Variant] = struct{}{}
		if variantInfo.payload == nil && matchCase.Binding != "" {
			return ExprType{}, fmt.Errorf("match case %d: enum '%s' variant '%s' does not carry a payload", index+1, subjectType.ValueType.Name, matchCase.Variant)
		}
		if variantInfo.payload != nil && matchCase.Binding == "" {
			return ExprType{}, fmt.Errorf("match case %d: enum '%s' variant '%s' requires payload binding syntax", index+1, subjectType.ValueType.Name, matchCase.Variant)
		}

		caseScope := newScope(scope)
		if matchCase.Binding != "" {
			caseScope.define(matchCase.Binding, *variantInfo.payload, false)
		}
		caseValueType, err := c.checkExprWithExpected(caseScope, matchCase.Value, ctx, expected)
		if err != nil {
			return ExprType{}, fmt.Errorf("match case %d: %w", index+1, err)
		}
		if caseValueType.Fallible {
			return ExprType{}, fmt.Errorf("match case %d: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", index+1)
		}
		if !hasResultType {
			resultType = caseValueType.ValueType
			hasResultType = true
			continue
		}
		if ok, joinErr := joinArmTypes(&resultType, caseValueType.ValueType); joinErr != nil {
			return ExprType{}, joinErr
		} else if !ok {
			return ExprType{}, fmt.Errorf("match case %d: result type %s does not match %s", index+1, caseValueType.ValueType, resultType)
		}
	}

	if !hasAllEnumVariantsCovered(enumDecl, seenVariants) {
		return ExprType{}, fmt.Errorf("non-exhaustive match over enum '%s'", subjectType.ValueType.Name)
	}
	return ExprType{ValueType: resultType}, nil
}

func (c checker) checkConditionSwitchExpr(scope *scope, expr ast.SwitchExpr, ctx functionContext, expected *Type) (ExprType, error) {
	var resultType Type
	hasResultType := false

	for index, switchCase := range expr.Cases {
		conditionType, err := c.checkExpr(scope, switchCase.Match, ctx)
		if err != nil {
			return ExprType{}, fmt.Errorf("condition switch case %d: %w", index+1, err)
		}
		if conditionType.Fallible {
			return ExprType{}, fmt.Errorf("condition switch case %d: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", index+1)
		}
		if conditionType.ValueType != (Type{Base: BaseTypeBool}) {
			return ExprType{}, fmt.Errorf("condition switch case must be Bool")
		}

		caseValueType, err := c.checkExprWithExpected(scope, switchCase.Value, ctx, expected)
		if err != nil {
			return ExprType{}, fmt.Errorf("condition switch case %d: %w", index+1, err)
		}
		if caseValueType.Fallible {
			return ExprType{}, fmt.Errorf("condition switch case %d: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error", index+1)
		}
		if !hasResultType {
			resultType = caseValueType.ValueType
			hasResultType = true
			continue
		}
		if ok, joinErr := joinArmTypes(&resultType, caseValueType.ValueType); joinErr != nil {
			return ExprType{}, joinErr
		} else if !ok {
			if hasMatchingShapeDifferentDimensions(caseValueType.ValueType, resultType) {
				return ExprType{}, fmt.Errorf("condition switch result arms must have matching dimensions")
			}
			return ExprType{}, fmt.Errorf("condition switch result arms must have matching types")
		}
	}

	if expr.Else == nil {
		return ExprType{}, fmt.Errorf("condition switch requires else arm")
	}

	elseType, err := c.checkExprWithExpected(scope, expr.Else, ctx, expected)
	if err != nil {
		return ExprType{}, fmt.Errorf("condition switch else: %w", err)
	}
	if elseType.Fallible {
		return ExprType{}, fmt.Errorf("condition switch else: fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !hasResultType {
		return ExprType{ValueType: elseType.ValueType}, nil
	}
	if ok, joinErr := joinArmTypes(&resultType, elseType.ValueType); joinErr != nil {
		return ExprType{}, joinErr
	} else if !ok {
		if hasMatchingShapeDifferentDimensions(elseType.ValueType, resultType) {
			return ExprType{}, fmt.Errorf("condition switch result arms must have matching dimensions")
		}
		return ExprType{}, fmt.Errorf("condition switch result arms must have matching types")
	}

	return ExprType{ValueType: resultType}, nil
}

func hasMatchingShapeDifferentDimensions(left Type, right Type) bool {
	return left.Base == right.Base &&
		left.Name == right.Name &&
		left.IsArray == right.IsArray &&
		left.ArrayDepth == right.ArrayDepth &&
		left.IsVector == right.IsVector &&
		left.IsMatrix == right.IsMatrix &&
		left.Dimension != right.Dimension
}

func (c checker) checkSwitchCaseLabelType(scope *scope, expr ast.Expr, ctx functionContext, subjectType Type) (Type, error) {
	if label, ok := expr.(ast.FieldAccessExpr); ok {
		if target, ok := label.Target.(ast.IdentifierExpr); ok && target.Name == ast.OptionTypeName {
			// A case label names a variant; it is not a value, and so it
			// takes its Option type from the subject.
			return c.checkOptionCaseLabel(label.Field, subjectType)
		}
	}
	exprType, err := c.checkExpr(scope, expr, ctx)
	if err != nil {
		return Type{}, err
	}
	if exprType.Fallible {
		return Type{}, fmt.Errorf("case label must not be fallible")
	}
	switch expr.(type) {
	case ast.IntegerLiteral, ast.FloatLiteral, ast.BoolLiteral, ast.StringLiteralExpr:
		return exprType.ValueType, nil
	case ast.FieldAccessExpr:
		if exprType.ValueType.IsFunction {
			if _, isEnum := c.lookupEnum(subjectType.Name); isEnum {
				return Type{}, fmt.Errorf("enum '%s' variant '%s' requires one payload argument; a switch label names a variant without a payload, so use match to bind it", subjectType.Name, expr.(ast.FieldAccessExpr).Field)
			}
		}
		if _, ok := c.lookupEnum(exprType.ValueType.Name); !ok {
			return Type{}, fmt.Errorf("case labels must match switch subject type")
		}
		return exprType.ValueType, nil
	default:
		return Type{}, fmt.Errorf("case label must be int, float, bool, string literal, or qualified enum variant")
	}
}

func isSwitchSubjectTypeSupported(c checker, valueType Type) bool {
	if valueType.IsArray || valueType.IsVector || valueType.IsMatrix {
		return false
	}
	switch valueType.Base {
	case BaseTypeInt, BaseTypeFloat:
		return valueType.Dimension.IsDimensionless()
	case BaseTypeBool, BaseTypeString:
		return true
	default:
		return isEnumType(c, valueType)
	}
}

func switchCaseKey(expr ast.Expr) (string, error) {
	switch node := expr.(type) {
	case ast.IntegerLiteral:
		return "int:" + node.Value, nil
	case ast.FloatLiteral:
		return "float:" + node.Value, nil
	case ast.BoolLiteral:
		if node.Value {
			return "bool:true", nil
		}
		return "bool:false", nil
	case ast.StringLiteralExpr:
		return "string:" + node.Value, nil
	case ast.FieldAccessExpr:
		return enumCaseLabel(node)
	default:
		return "", fmt.Errorf("case label must be int, float, bool, string literal, or qualified enum variant")
	}
}

func enumCaseLabel(expr ast.FieldAccessExpr) (string, error) {
	enumTypeName, variant, ok := flattenEnumValueExpr(expr)
	if !ok {
		return "", fmt.Errorf("switch case enum label must be qualified as EnumName.Variant")
	}
	return enumTypeName + "." + variant, nil
}

func flattenEnumValueExpr(expr ast.FieldAccessExpr) (string, string, bool) {
	switch target := expr.Target.(type) {
	case ast.IdentifierExpr:
		return target.Name, expr.Field, true
	case ast.FieldAccessExpr:
		enumName, ok := flattenEnumTypeNameFromFieldAccess(target)
		if !ok {
			return "", "", false
		}
		return enumName, expr.Field, true
	default:
		return "", "", false
	}
}

func flattenEnumTypeNameFromFieldAccess(expr ast.FieldAccessExpr) (string, bool) {
	parts := make([]string, 0, 2)
	current := ast.Expr(expr)
	for {
		fieldExpr, ok := current.(ast.FieldAccessExpr)
		if !ok {
			break
		}
		parts = append([]string{fieldExpr.Field}, parts...)
		current = fieldExpr.Target
	}
	identifier, ok := current.(ast.IdentifierExpr)
	if !ok {
		return "", false
	}
	parts = append([]string{identifier.Name}, parts...)
	if len(parts) != 2 {
		return "", false
	}
	return parts[0] + "." + parts[1], true
}

func extractEnumVariantName(expr ast.FieldAccessExpr, expectedEnumName string) (string, bool) {
	enumName, variant, ok := flattenEnumValueExpr(expr)
	if !ok || enumName != expectedEnumName {
		return "", false
	}
	return variant, true
}

func hasAllEnumVariantsCovered(info enumInfo, seen map[string]struct{}) bool {
	if len(info.variants) != len(seen) {
		return false
	}
	for variant := range info.variants {
		if _, ok := seen[variant]; !ok {
			return false
		}
	}
	return true
}

func (c checker) checkCallExpr(scope *scope, expr ast.CallExpr, ctx functionContext) (ExprType, error) {
	if enumName, variantName, ok := c.enumVariantFromCallee(expr.Callee); ok {
		enumDecl, exists := c.lookupEnum(enumName)
		if !exists {
			goto regularCall
		}
		variant, exists := enumDecl.variants[variantName]
		if !exists {
			return ExprType{}, fmt.Errorf("enum '%s' has no variant '%s'", enumName, variantName)
		}
		if variant.payload == nil {
			if len(expr.Arguments) != 0 {
				return ExprType{}, fmt.Errorf("enum '%s' variant '%s' does not accept a payload", enumName, variantName)
			}
			return ExprType{ValueType: Type{Name: enumName}}, nil
		}
		if len(expr.Arguments) != 1 {
			return ExprType{}, fmt.Errorf("enum '%s' variant '%s' requires exactly 1 payload argument", enumName, variantName)
		}
		payloadType, err := c.checkExprWithExpected(scope, expr.Arguments[0], ctx, c.optionExpected(variant.payload))
		if err != nil {
			return ExprType{}, err
		}
		if payloadType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isAssignable(payloadType.ValueType, *variant.payload) {
			return ExprType{}, fmt.Errorf("enum '%s' variant '%s' payload expects %s, got %s", enumName, variantName, *variant.payload, payloadType.ValueType)
		}
		return ExprType{ValueType: Type{Name: enumName}}, nil
	}

regularCall:
	calleeName, hasDirectName := flattenDirectCallName(expr.Callee)
	if hasDirectName && strings.HasPrefix(calleeName, "Assert.") {
		if len(expr.TypeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", calleeName)
		}
		// Assert.True remains available to ordinary source as the explicit
		// runtime-validation path. Require is compiler-owned and must never
		// fall back to runtime behavior for dynamic inputs.
		if !ctx.isTestFile && calleeName != "Assert.True" {
			return ExprType{}, fmt.Errorf("Assert is only available in .octest files")
		}
		return c.checkAssertCallExpr(scope, calleeName, expr.Arguments, ctx)
	}
	if hasDirectName && strings.HasPrefix(calleeName, "StaticAssert.") {
		if len(expr.TypeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", calleeName)
		}
		return c.checkAssertCallExpr(scope, calleeName, expr.Arguments, ctx)
	}
	if hasDirectName && calleeName == "SkipTest" {
		if len(expr.TypeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", calleeName)
		}
		if !ctx.isTestFile {
			return ExprType{}, fmt.Errorf("SkipTest is only available in .octest files")
		}
		if !ctx.isFact && !ctx.isTheory {
			return ExprType{}, fmt.Errorf("SkipTest is only available in [Fact] or [Theory] tests")
		}
		return c.checkSkipTestCallExpr(scope, expr.Arguments, ctx)
	}
	if hasDirectName && calleeName == "error" {
		if len(expr.TypeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'error' does not accept type arguments")
		}
		if len(expr.Arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'error' expects 1 argument, got %d", len(expr.Arguments))
		}
		if _, ok := expr.Arguments[0].(ast.StringLiteralExpr); !ok {
			return ExprType{}, fmt.Errorf("error() requires a string literal")
		}
		return ExprType{ValueType: Type{Base: BaseTypeError}}, nil
	}
	if hasDirectName {
		if primitive, ok := directMakeHostPrimitiveName(calleeName); ok && ctx.isMakeFile && !ctx.requiresMakeAuthority {
			if ctx.isMakePure {
				return ExprType{}, fmt.Errorf("function %s is marked [Pure] but calls Make.%s, which requires host authority; move the call to a [RequiresAuthority] helper or pass read data into the pure planner", ctx.name, primitive)
			}
			return ExprType{}, fmt.Errorf("function %s calls Make.%s and must be marked [RequiresAuthority]", ctx.name, primitive)
		}
		if json, ok := builtin.LookupJson(calleeName); ok {
			return c.checkJsonCall(scope, json, expr, ctx)
		}
		if namespace, symbol, ok := splitTwoSegmentQualifiedName(calleeName); ok {
			if builtinName, mapped := builtin.ResolveNamespacedAlias(namespace, symbol); mapped {
				if _, imported := c.importedPackages[namespace]; !imported && !builtin.IsCompilerOwnedNamespace(namespace) {
					return ExprType{}, fmt.Errorf("unknown namespace/module '%s'; did you forget `import %s`?", namespace, namespace)
				}
				result, err := c.checkBuiltinCallExpr(scope, builtinName, expr.TypeArguments, expr.Arguments, ctx)
				if err != nil {
					// The builtin behind a namespaced call has an internal
					// name. A diagnostic names the function as it was written.
					return ExprType{}, errors.New(strings.ReplaceAll(err.Error(), "'"+builtinName+"'", "'"+calleeName+"'"))
				}
				return result, nil
			}
		}
	}
	if hasDirectName && calleeName == "Int" && len(expr.Arguments) == 1 {
		return ExprType{}, fmt.Errorf("Int(...) is not a conversion in Oct because float-to-int conversion must choose a rounding policy explicitly. Use FloorToInt(x), CeilToInt(x), or RoundToInt(x). For sample counts, FloorToInt(sampleRate * duration) is usually intended.")
	}
	if hasDirectName {
		if random, ok := builtin.ResolveRandomCall(calleeName, c.packageName); ok {
			return c.checkRandomTableCall(scope, calleeName, random, expr.TypeArguments, expr.Arguments, ctx)
		}
	}
	if hasDirectName && (builtin.IsName(calleeName) || calleeName == builtin.PrintPart) {
		return c.checkBuiltinCallExpr(scope, calleeName, expr.TypeArguments, expr.Arguments, ctx)
	}
	if len(expr.TypeArguments) > 0 {
		if hasDirectName {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", calleeName)
		}
		return ExprType{}, fmt.Errorf("call target does not accept type arguments")
	}

	if ident, ok := expr.Callee.(ast.IdentifierExpr); ok {
		if binding, exists := scope.lookup(ident.Name); exists {
			if !binding.valueType.IsFunction {
				return ExprType{}, fmt.Errorf("call target must be a function value, got %s", binding.valueType)
			}
			signature, ok := c.functionTypes[binding.valueType.FunctionSignature]
			if !ok {
				return ExprType{}, fmt.Errorf("internal error: missing function type metadata for %s", binding.valueType.FunctionSignature)
			}
			return c.checkFunctionCallArguments(ident.Name, signature, scope, expr.Arguments, ctx)
		}
	}

	if hasDirectName {
		if signature, ok := c.lookupNamedFlowSignature(calleeName); ok {
			return c.checkFlowCallArguments(calleeName, signature, scope, expr.Arguments, ctx)
		}
		if signature, ok := c.lookupNamedFunctionSignature(calleeName); ok {
			return c.checkFunctionCallArguments(calleeName, signature, scope, expr.Arguments, ctx)
		}
		if signature, ok := c.lookupNamedWrapperFunctionSignature(calleeName); ok {
			return c.checkFunctionCallArguments(calleeName, signature, scope, expr.Arguments, ctx)
		}
		if dot := strings.Index(calleeName, "."); dot >= 0 {
			pkgName := calleeName[:dot]
			symbol := calleeName[dot+1:]
			imported, ok := c.importedPackages[pkgName]
			if !ok {
				// A compiler-owned namespace exists without an import, so the
				// missing thing is the function and not the package.
				if builtin.IsCompilerOwnedNamespace(pkgName) {
					return ExprType{}, fmt.Errorf("package '%s' has no function '%s'", pkgName, symbol)
				}
				// The checker sees only what the file imports, so it cannot
				// tell a missing import from a package that does not exist.
				// A capitalized qualifier is spelled like a package, and a
				// missing import is the usual cause.
				if pkgName != "" && pkgName[0] >= 'A' && pkgName[0] <= 'Z' {
					return ExprType{}, fmt.Errorf("unknown package '%s'; did you forget `import %s`?", pkgName, pkgName)
				}
				return ExprType{}, fmt.Errorf("unknown package '%s'", pkgName)
			}
			if _, exists := imported.records[symbol]; exists {
				return ExprType{}, fmt.Errorf("package-qualified type '%s.%s' used where a function is required", pkgName, symbol)
			}
			if _, exists := imported.enums[symbol]; exists {
				return ExprType{}, fmt.Errorf("package-qualified type '%s.%s' used where a function is required", pkgName, symbol)
			}
			return ExprType{}, fmt.Errorf("package '%s' has no function '%s'", pkgName, symbol)
		}
	}
	calleeType, err := c.checkExpr(scope, expr.Callee, ctx)
	if err != nil {
		return ExprType{}, err
	}
	if calleeType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !calleeType.ValueType.IsFunction {
		if hasDirectName {
			return ExprType{}, fmt.Errorf("undefined function: %s", calleeName)
		}
		return ExprType{}, fmt.Errorf("call target must be a function value, got %s", calleeType.ValueType)
	}
	signature, ok := c.functionTypes[calleeType.ValueType.FunctionSignature]
	if !ok {
		return ExprType{}, fmt.Errorf("internal error: missing function type metadata for %s", calleeType.ValueType.FunctionSignature)
	}
	return c.checkFunctionCallArguments(calleeType.ValueType.FunctionSignature, signature, scope, expr.Arguments, ctx)
}

func (c checker) checkSkipTestCallExpr(scope *scope, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if len(arguments) != 1 {
		return ExprType{}, fmt.Errorf("function 'SkipTest' expects 1 argument, got %d", len(arguments))
	}
	reasonType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if reasonType.ValueType != (Type{Base: BaseTypeString}) {
		return ExprType{}, fmt.Errorf("function 'SkipTest' argument 1 expects String, got %s", reasonType.ValueType)
	}
	if literal, ok := arguments[0].(ast.StringLiteralExpr); ok {
		if strings.TrimSpace(literal.Value) == "" {
			return ExprType{}, fmt.Errorf("SkipTest reason must be non-empty")
		}
	}
	return ExprType{ValueType: Type{Base: BaseTypeVoid}}, nil
}

func (c checker) enumVariantFromCallee(expr ast.Expr) (string, string, bool) {
	switch node := expr.(type) {
	case ast.FieldAccessExpr:
		enumName, variantName, ok := flattenEnumValueExpr(node)
		return enumName, variantName, ok
	default:
		return "", "", false
	}
}

func flowInstanceType(flowName string, signature flowSignature) Type {
	resultType := signature.returnType
	resultCopy := resultType
	return Type{IsFlowInstance: true, FlowIdentity: flowName, FlowResultType: resultType.String(), FlowResult: &resultCopy, FlowInput: signature.inputType, FlowYield: signature.yieldType}
}

func (c checker) checkFlowCallArguments(displayName string, signature flowSignature, scope *scope, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if len(arguments) != len(signature.parameters) {
		return ExprType{}, fmt.Errorf("flow '%s' expects %d arguments, got %d", displayName, len(signature.parameters), len(arguments))
	}
	for i, argumentExpr := range arguments {
		argumentType, err := c.checkExprWithExpected(scope, argumentExpr, ctx, &signature.parameters[i])
		if err != nil {
			return ExprType{}, err
		}
		if argumentType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		expected := signature.parameters[i]
		if !isAssignable(argumentType.ValueType, expected) {
			if !c.isRefinedExpected(expected) {
				return ExprType{}, fmt.Errorf("flow '%s' argument %d expects %s, got %s", displayName, i+1, expected, argumentType.ValueType)
			}
			if err := c.admitRefined(scope, argumentExpr, argumentType.ValueType, expected); err != nil {
				return ExprType{}, fmt.Errorf("flow '%s' argument %d: %w", displayName, i+1, err)
			}
		}
	}
	return ExprType{ValueType: flowInstanceType(displayName, signature)}, nil
}

func (c checker) checkFunctionCallArguments(displayName string, signature functionSignature, scope *scope, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if signature.isArtifact {
		location := ctx.sourcePath
		if location == "" {
			location = "<source>"
		}
		return ExprType{}, fmt.Errorf("%s: function %s directly calls artifact entry point %s; [Artifact] functions are invoked only by the explicit artifact-generation phase", location, ctx.name, displayName)
	}
	if len(arguments) != len(signature.parameters) {
		return ExprType{}, fmt.Errorf("function '%s' expects %d arguments, got %d", displayName, len(signature.parameters), len(arguments))
	}
	// A signature written with bare UI is instantiated per call: its UI
	// parameters take a UI of any message, all of them must agree, and the
	// result has that message (ui_message.go).
	uiJoin := (*uiMessageJoin)(nil)
	if c.isUIPolymorphic(signature) {
		uiJoin = newUIMessageJoin(displayName)
		instantiated := signature
		instantiated.parameters = make([]Type, len(signature.parameters))
		for i, parameter := range signature.parameters {
			if parameter.Base == BaseTypeUI && parameter.UIMessage == uiMessagePoly {
				parameter.UIMessage = uiMessageAny
			}
			instantiated.parameters[i] = parameter
		}
		signature = instantiated
	}
	for i, argumentExpr := range arguments {
		argumentType, err := c.checkExprWithExpected(scope, argumentExpr, ctx, &signature.parameters[i])
		if err != nil {
			return ExprType{}, err
		}
		if argumentType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if argumentType.ValueType.Base == BaseTypeVoid {
			return ExprType{}, fmt.Errorf("Void result cannot be used as a value")
		}
		if !isAssignable(argumentType.ValueType, signature.parameters[i]) {
			if !c.isRefinedExpected(signature.parameters[i]) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", displayName, i+1, signature.parameters[i], argumentType.ValueType)
			}
			if err := c.admitRefined(scope, argumentExpr, argumentType.ValueType, signature.parameters[i]); err != nil {
				return ExprType{}, fmt.Errorf("function '%s' argument %d: %w", displayName, i+1, err)
			}
		}
		if uiJoin != nil && signature.parameters[i].UIMessage == uiMessageAny {
			uiJoin.add(i, argumentType.ValueType)
			if uiJoin.err != nil {
				return ExprType{}, uiJoin.err
			}
		}
	}
	if uiJoin != nil && signature.returnType.Base == BaseTypeUI && signature.returnType.UIMessage == uiMessagePoly {
		return ExprType{ValueType: withUIMessage(signature.returnType, uiJoin.message), Fallible: signature.isFallible}, nil
	}
	if strings.HasPrefix(displayName, "__oct_refine_") && len(arguments) == 1 {
		conceptName := strings.TrimPrefix(displayName, "__oct_refine_")
		if refinement, ok := c.refinements[conceptName]; ok {
			if candidate, known := c.evalConstantExpr(scope, arguments[0]); known {
				proofScope := newScope(scope)
				proofScope.defineConstant("Self", candidate)
				for _, requirement := range refinement.requirements {
					result, evaluable := c.evalConstantExpr(proofScope, requirement.Condition)
					if evaluable && result.kind == constantBool && !result.boolean {
						explanation := requirement.Explanation
						if explanation == "" {
							explanation = "requirement was not satisfied"
						}
						return ExprType{}, fmt.Errorf("invalid compile-time-known construction of refined concept %s from %s: %s (failed requirement: %s)", conceptName, formatRequirementExpr(arguments[0]), explanation, formatRequirementExpr(requirement.Condition))
					}
				}
			}
		}
	}
	return ExprType{ValueType: signature.returnType, Fallible: signature.isFallible}, nil
}

func (c checker) lookupNamedFunctionSignature(name string) (functionSignature, bool) {
	lookupName := name
	lookupTable := c.functions
	calleePackage := ""
	if dot := strings.Index(name, "."); dot >= 0 {
		pkgName := name[:dot]
		symbol := name[dot+1:]
		imported, ok := c.importedPackages[pkgName]
		if !ok {
			return functionSignature{}, false
		}
		lookupName = symbol
		lookupTable = imported.functions
		calleePackage = pkgName
	}
	signature, ok := lookupTable[lookupName]
	if !ok {
		return functionSignature{}, false
	}
	if calleePackage != "" {
		signature = c.qualifyImportedSignature(calleePackage, signature)
	}
	return signature, true
}

func (c checker) lookupNamedWrapperFunctionSignature(name string) (functionSignature, bool) {
	lookupName := name
	lookupTable := c.wrapperFunctions
	calleePackage := ""
	if dot := strings.Index(name, "."); dot >= 0 {
		pkgName := name[:dot]
		symbol := name[dot+1:]
		imported, ok := c.importedPackages[pkgName]
		if !ok {
			return functionSignature{}, false
		}
		lookupName = symbol
		lookupTable = imported.wrapperFunctions
		calleePackage = pkgName
	}
	signature, ok := lookupTable[lookupName]
	if !ok {
		return functionSignature{}, false
	}
	if calleePackage != "" {
		signature = c.qualifyImportedSignature(calleePackage, signature)
	}
	return signature, true
}

func (c checker) lookupNamedFlowSignature(name string) (flowSignature, bool) {
	lookupName := name
	lookupTable := c.flows
	if dot := strings.Index(name, "."); dot >= 0 {
		pkgName := name[:dot]
		symbol := name[dot+1:]
		imported, ok := c.importedPackages[pkgName]
		if !ok {
			return flowSignature{}, false
		}
		lookupName = symbol
		lookupTable = imported.flows
	}
	signature, ok := lookupTable[lookupName]
	return signature, ok
}

func flattenDirectCallName(expr ast.Expr) (string, bool) {
	switch node := expr.(type) {
	case ast.IdentifierExpr:
		return node.Name, true
	case ast.FieldAccessExpr:
		left, ok := node.Target.(ast.IdentifierExpr)
		if !ok {
			return "", false
		}
		return left.Name + "." + node.Field, true
	default:
		return "", false
	}
}

func splitTwoSegmentQualifiedName(name string) (string, string, bool) {
	dot := strings.Index(name, ".")
	if dot <= 0 || dot >= len(name)-1 {
		return "", "", false
	}
	if strings.Contains(name[dot+1:], ".") {
		return "", "", false
	}
	return name[:dot], name[dot+1:], true
}

func (c checker) checkAssertCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	voidType := ExprType{ValueType: Type{Base: BaseTypeVoid}}
	normalized := strings.TrimPrefix(callee, "Static")
	switch normalized {
	case "Assert.True", "Assert.False":
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		condType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if condType.Fallible {
			return ExprType{}, fmt.Errorf("function '%s' argument 1: %s", callee, genericUnhandledFallibleMessage())
		}
		if condType.ValueType != (Type{Base: BaseTypeBool}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Bool, got %s", callee, condType.ValueType)
		}
		msgType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if msgType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, msgType.ValueType)
		}
		return voidType, nil
	case "Assert.Equal":
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function '%s' expects 3 arguments, got %d", callee, len(arguments))
		}
		expectedType, actualType, err := c.checkComparedPair(scope, arguments[0], arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		// Only Assert.Error and Assert.LGTM take a fallible expression. An
		// assertion on a value needs the value: the result must be handled
		// first, as for any other argument.
		for i, operand := range []ExprType{expectedType, actualType} {
			if operand.Fallible {
				return ExprType{}, fmt.Errorf("function '%s' argument %d: %s", callee, i+1, genericUnhandledFallibleMessage())
			}
		}
		if !isAssignable(actualType.ValueType, expectedType.ValueType) || !isAssignable(expectedType.ValueType, actualType.ValueType) {
			return ExprType{}, fmt.Errorf("function '%s' arguments 1 and 2 must have the same type", callee)
		}
		if !supportsAssertEqualType(expectedType.ValueType) {
			return ExprType{}, fmt.Errorf("Assert.Equal does not support type %s in M24a", expectedType.ValueType)
		}
		msgType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if msgType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 3 expects String, got %s", callee, msgType.ValueType)
		}
		return voidType, nil
	case "Assert.Near":
		if len(arguments) != 4 {
			return ExprType{}, fmt.Errorf("function '%s' expects 4 arguments, got %d", callee, len(arguments))
		}
		expectedType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		actualType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		toleranceType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		for i, operand := range []ExprType{expectedType, actualType, toleranceType} {
			if operand.Fallible {
				return ExprType{}, fmt.Errorf("function '%s' argument %d: %s", callee, i+1, genericUnhandledFallibleMessage())
			}
		}
		if expectedType.ValueType.Base != BaseTypeFloat || actualType.ValueType.Base != BaseTypeFloat || toleranceType.ValueType.Base != BaseTypeFloat ||
			expectedType.ValueType.IsArray || actualType.ValueType.IsArray || toleranceType.ValueType.IsArray ||
			expectedType.ValueType.IsVector || actualType.ValueType.IsVector || toleranceType.ValueType.IsVector ||
			expectedType.ValueType.IsMatrix || actualType.ValueType.IsMatrix || toleranceType.ValueType.IsMatrix ||
			expectedType.ValueType.Name != "" || actualType.ValueType.Name != "" || toleranceType.ValueType.Name != "" {
			return ExprType{}, fmt.Errorf("Assert.Near supports only Float scalars in M24a")
		}
		if expectedType.ValueType.Dimension != actualType.ValueType.Dimension || expectedType.ValueType.Dimension != toleranceType.ValueType.Dimension {
			return ExprType{}, fmt.Errorf("Assert.Near requires matching dimensions for expected, actual, and tolerance")
		}
		msgType, err := c.checkExpr(scope, arguments[3], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if msgType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 4 expects String, got %s", callee, msgType.ValueType)
		}
		return voidType, nil
	case "Assert.Error":
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		resultType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if !resultType.Fallible {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects fallible expression, got %s", callee, resultType.ValueType)
		}
		msgType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if msgType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, msgType.ValueType)
		}
		return voidType, nil
	case "Assert.LGTM":
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		resultType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if !resultType.Fallible {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects fallible expression, got %s", callee, resultType.ValueType)
		}
		msgType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if msgType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, msgType.ValueType)
		}
		return ExprType{ValueType: resultType.ValueType}, nil
	default:
		return ExprType{}, fmt.Errorf("unsupported Assert function '%s'", callee)
	}
}

func supportsAssertEqualType(valueType Type) bool {
	if valueType.IsArray {
		return supportsAssertEqualType(peelArrayType(valueType))
	}
	if valueType.IsVector || valueType.IsMatrix {
		return false
	}
	if valueType.Name != "" {
		return true
	}
	switch valueType.Base {
	case BaseTypeBool, BaseTypeInt, BaseTypeFloat, BaseTypeString:
		return true
	default:
		return false
	}
}

func (c checker) qualifyImportedSignature(pkgName string, signature functionSignature) functionSignature {
	qualified := functionSignature{
		parameters: make([]Type, 0, len(signature.parameters)),
		returnType: c.qualifyImportedType(pkgName, signature.returnType),
		isFallible: signature.isFallible,
	}
	for _, parameter := range signature.parameters {
		qualified.parameters = append(qualified.parameters, c.qualifyImportedType(pkgName, parameter))
	}
	return qualified
}

func (c checker) qualifyImportedType(pkgName string, valueType Type) Type {
	if valueType.Base == BaseTypeUI && valueType.Name == "" {
		return c.qualifyImportedUIType(pkgName, valueType)
	}
	if valueType.Name == "" {
		return valueType
	}
	if isOptionTypeName(valueType.Name) {
		return c.qualifyImportedOptionType(pkgName, valueType)
	}
	if strings.Contains(valueType.Name, ".") {
		return valueType
	}
	imported := c.importedPackages[pkgName]
	if _, ok := imported.records[valueType.Name]; ok {
		valueType.Name = pkgName + "." + valueType.Name
		return valueType
	}
	if _, ok := imported.enums[valueType.Name]; ok {
		valueType.Name = pkgName + "." + valueType.Name
		return valueType
	}
	if _, ok := imported.refinements[valueType.Name]; ok {
		valueType.Name = pkgName + "." + valueType.Name
		return valueType
	}
	return valueType
}

var makeHostPrimitiveNames = map[string]struct{}{
	"Exec": {}, "ExecIn": {}, "Tool": {}, "Env": {}, "Exists": {}, "IsFile": {}, "IsDir": {},
	"MkdirAll": {}, "Remove": {}, "Copy": {}, "ReadText": {}, "WriteText": {},
	"Glob": {}, "ModifiedTime": {}, "HashFile": {},
}

func directMakeHostPrimitiveName(callee string) (string, bool) {
	const prefix = "Make."
	if !strings.HasPrefix(callee, prefix) {
		return "", false
	}
	name := strings.TrimPrefix(callee, prefix)
	_, ok := makeHostPrimitiveNames[name]
	return name, ok
}

// randomPackageType is the type of a record declared in package Random, as
// code in the checked package names it: bare inside package Random and
// package-qualified everywhere else.
func (c checker) randomPackageType(record string) Type {
	if c.packageName == builtin.RandomNamespace {
		return Type{Name: record}
	}
	return Type{Name: builtin.RandomNamespace + "." + record}
}

// checkRandomTableCall types a call to a Random or Entropy builtin
// from its entry in the builtin table: the import, the argument count, every
// argument type and fallibility. callee is the name as written. The caller has
// already established that the name resolves from the checked package, so an
// unqualified callee only arrives here from inside the builtin's own package.
// A compiler-owned namespace, such as Entropy, needs no import.
func (c checker) checkRandomTableCall(scope *scope, callee string, random builtin.RandomBuiltin, typeArguments []ast.TypeRef, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if c.packageName != random.Namespace && !builtin.IsCompilerOwnedNamespace(random.Namespace) {
		if _, imported := c.importedPackages[random.Namespace]; !imported {
			return ExprType{}, fmt.Errorf("unknown namespace/module '%s'; did you forget `import %s`?", random.Namespace, random.Namespace)
		}
	}
	if len(typeArguments) > 0 {
		return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
	}
	if len(arguments) != len(random.Parameters) {
		noun := "arguments"
		if len(random.Parameters) == 1 {
			noun = "argument"
		}
		return ExprType{}, fmt.Errorf("function '%s' expects %d %s, got %d", callee, len(random.Parameters), noun, len(arguments))
	}
	for index, parameter := range random.Parameters {
		argumentType, err := c.checkExpr(scope, arguments[index], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if argumentType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		want := Type{Base: BaseType(parameter)}
		if parameter == builtin.RandomParameterStream {
			want = c.randomPackageType(string(parameter))
		}
		if argumentType.ValueType != want {
			return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, index+1, want, argumentType.ValueType)
		}
	}
	result := Type{Base: BaseType(random.Result)}
	if random.ResultInPackage {
		result = c.randomPackageType(random.Result)
	}
	return ExprType{ValueType: result, Fallible: random.Fallible}, nil
}

func (c checker) checkBuiltinCallExpr(scope *scope, callee string, typeArguments []ast.TypeRef, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	switch callee {
	case "Print.Line", "Print.CsvRow":
		if len(typeArguments) != 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		stringsType := withArrayDepth(Type{Base: BaseTypeString}, 1)
		arg, err := c.checkExprWithExpected(scope, builtin.PrintCollectionArgument(arguments[0]), ctx, &stringsType)
		if err != nil {
			return ExprType{}, fmt.Errorf("function '%s': %w", callee, err)
		}
		if arg.Fallible {
			return ExprType{}, errors.New(genericUnhandledFallibleMessage())
		}
		if arg.ValueType != stringsType {
			return ExprType{}, fmt.Errorf("function '%s' expects a collection literal or String[], got %s", callee, arg.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	case builtin.PrintPart:
		part, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if part.Fallible {
			return ExprType{}, errors.New(genericUnhandledFallibleMessage())
		}
		if isRealNumericScalar(part.ValueType) || part.ValueType == (Type{Base: BaseTypeString}) || part.ValueType == (Type{Base: BaseTypeBool}) {
			return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
		}
		return ExprType{}, fmt.Errorf("print collection elements must be String, Bool, Int, or Float, got %s", part.ValueType)
	}
	callee = builtin.CanonicalName(callee)
	if err := builtin.ValidateCallShape(callee, len(arguments), len(typeArguments)); err != nil {
		return ExprType{}, err
	}
	if callee == "TupleProbe" || callee == "BoolIntProbe" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 0 {
			return ExprType{}, fmt.Errorf("function '%s' expects 0 arguments, got %d", callee, len(arguments))
		}
		if callee == "TupleProbe" {
			return ExprType{ValueType: Type{Tuple: &tupleType{Elements: []Type{{Base: BaseTypeInt}, {Base: BaseTypeInt}}}}}, nil
		}
		return ExprType{ValueType: Type{Tuple: &tupleType{Elements: []Type{{Base: BaseTypeBool}, {Base: BaseTypeInt}}}}}, nil
	}
	if callee == "PlotLine" || callee == "PlotScatter" || callee == "PlotRenderLine" || callee == "PlotRenderScatter" || callee == "PlotRenderHistogram" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkPlotBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "WriteOctagon" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'WriteOctagon' does not accept type arguments")
		}
		return c.checkWriteOctagonBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "ArtifactWriteText" || callee == "ArtifactWriteLines" || callee == "ArtifactWriteMarkdown" || callee == "ArtifactWriteCsv" || callee == "ArtifactWriteOctagon" || callee == "ArtifactDocumentMarkdown" || callee == "ArtifactDocumentDocx" || callee == "ArtifactDocumentLatex" || callee == "ArtifactDocumentPdf" || callee == "ArtifactCompileData" || callee == "ArtifactProgress" || callee == "ArtifactCheckpoint" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkArtifactBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "LoadOctagon" {
		return c.checkLoadOctagonBuiltinCallExpr(scope, callee, typeArguments, arguments, ctx)
	}
	if callee == "XlsxCreateWorkbook" || callee == "XlsxAddSheet" || callee == "XlsxSetCellString" || callee == "XlsxSetCellFloat" || callee == "XlsxSaveWorkbook" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkXlsxBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "ImageLoad" || callee == "ImageSave" || callee == "ImageEncodePng" || callee == "ImageWidth" || callee == "ImageHeight" || callee == "ImageFormat" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkImageBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "PdfNewPage" || callee == "PdfDrawText" || callee == "PdfDrawTextStyled" || callee == "PdfDrawImage" || callee == "PdfDrawImageSized" || callee == "PdfDrawImageBytes" || callee == "PdfDrawImageBytesSized" || callee == "PdfSave" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkPdfBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "FileReadText" || callee == "FileWriteText" || callee == "FileReadBytes" || callee == "FileWriteBytes" || callee == "FileReadLines" || callee == "FileWriteLines" || callee == "FileExists" || callee == "FileDelete" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkFileBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "PathJoin" || callee == "PathBaseName" || callee == "PathExtension" || callee == "PathStem" || callee == "PathParent" || callee == "PathClean" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkPathBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "DirectoryList" || callee == "DirectoryMake" || callee == "DirectoryMakeAll" || callee == "DirectoryRemoveAll" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkDirectoryBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "CsvRead" || callee == "CsvReadRows" || callee == "CsvReadTable" || callee == "CsvReadMatrix" || callee == "CsvWrite" || callee == "CsvWriteRows" || callee == "CsvWriteTable" || callee == "CsvWriteMatrix" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkCSVBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "ZipListEntries" || callee == "ZipExtractAll" || callee == "ZipCreateFromFiles" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkArchiveBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "GzipCompressBytes" || callee == "GzipDecompressBytes" || callee == "GzipCompressFile" || callee == "GzipDecompressFile" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkCompressionBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "HashSha256Bytes" || callee == "HashSha256Text" || callee == "HashSha256File" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkHashBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if strings.HasPrefix(callee, "Make") && strings.HasSuffix(callee, "Raw") {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkMakeHostBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "RegexIsMatch" || callee == "RegexFindAll" || callee == "RegexReplaceAll" || callee == "RegexSplit" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkRegexBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "TimeNowIso8601" || callee == "TimeParseIso8601" || callee == "TimeFormatIso8601" || callee == "TimeUnixSecondsNow" || callee == "TimeFormatUnixSecond" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		return c.checkTimeBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "Append" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Append' does not accept type arguments")
		}
		return c.checkAppendBuiltinCallExpr(scope, callee, arguments, ctx)
	}
	if callee == "ArrayCrossSection" || callee == "Array.CrossSection" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Array.CrossSection' does not accept type arguments")
		}
		return c.checkArrayCrossSectionBuiltinCallExpr(scope, arguments, ctx)
	}
	if callee == "ArrayWhere" || callee == "Array.Where" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Array.Where' does not accept type arguments")
		}
		return c.checkArrayWhereBuiltinCallExpr(scope, arguments, ctx)
	}
	if callee == "Step" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Step' does not accept type arguments")
		}
		if len(arguments) < 1 || len(arguments) > 2 {
			return ExprType{}, fmt.Errorf("function 'Step' expects a flow and its declared turn input, got %d arguments", len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if flowType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !flowType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'Step' argument 1 expects FlowInstance<T>, got %s", flowType.ValueType)
		}
		if flowType.ValueType.FlowInput == nil && len(arguments) == 2 {
			return ExprType{}, fmt.Errorf("function 'Step' cannot supply input to a non-input flow")
		}
		if flowType.ValueType.FlowInput != nil && len(arguments) == 1 {
			return ExprType{}, fmt.Errorf("function 'Step' requires turn input of type %s", *flowType.ValueType.FlowInput)
		}
		if len(arguments) == 2 {
			input, err := c.checkExprWithExpected(scope, arguments[1], ctx, flowType.ValueType.FlowInput)
			if err != nil {
				return ExprType{}, err
			}
			if input.Fallible {
				return ExprType{}, fmt.Errorf("function 'Step' turn input expects %s, got %s", *flowType.ValueType.FlowInput, input.ValueType)
			}
			if !isAssignable(input.ValueType, *flowType.ValueType.FlowInput) {
				if !c.isRefinedExpected(*flowType.ValueType.FlowInput) {
					return ExprType{}, fmt.Errorf("function 'Step' turn input expects %s, got %s", *flowType.ValueType.FlowInput, input.ValueType)
				}
				if err := c.admitRefined(scope, arguments[1], input.ValueType, *flowType.ValueType.FlowInput); err != nil {
					return ExprType{}, fmt.Errorf("function 'Step' turn input: %w", err)
				}
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeVoid}}, nil
	}
	if callee == "DidYield" || callee == "Yielded" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if !flowType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function '%s' expects FlowInstance argument", callee)
		}
		if flowType.ValueType.FlowYield == nil {
			return ExprType{}, fmt.Errorf("function '%s' requires a yielding flow", callee)
		}
		if callee == "DidYield" {
			return ExprType{ValueType: Type{Base: BaseTypeBool}}, nil
		}
		return ExprType{ValueType: *flowType.ValueType.FlowYield, Fallible: true}, nil
	}
	if callee == "Query.First" || callee == "Query.Any" || callee == "Query.Count" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 yielding flow argument, got %d", callee, len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if flowType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly before query terminal consumption")
		}
		if !flowType.ValueType.IsFlowInstance || flowType.ValueType.FlowYield == nil {
			return ExprType{}, fmt.Errorf("function '%s' requires a yielding flow", callee)
		}
		if flowType.ValueType.FlowInput != nil {
			return ExprType{}, fmt.Errorf("function '%s' requires a no-input query/generator flow", callee)
		}
		switch callee {
		case "Query.First":
			return ExprType{ValueType: *flowType.ValueType.FlowYield, Fallible: true}, nil
		case "Query.Any":
			return ExprType{ValueType: Type{Base: BaseTypeBool}}, nil
		default:
			return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
		}
	}
	if callee == "Active" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Active' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Active' expects 1 argument, got %d", len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if flowType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !flowType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'Active' argument 1 expects FlowInstance<T>, got %s", flowType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "Result" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Result' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Result' expects 1 argument, got %d", len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if flowType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !flowType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'Result' argument 1 expects FlowInstance<T>, got %s", flowType.ValueType)
		}
		if flowType.ValueType.FlowResult == nil {
			return ExprType{}, fmt.Errorf("internal error: missing flow result type metadata")
		}
		return ExprType{ValueType: *flowType.ValueType.FlowResult, Fallible: true}, nil
	}
	if callee == "Complete" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Complete' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Complete' expects 1 argument, got %d", len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if flowType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !flowType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'Complete' argument 1 expects FlowInstance<T>, got %s", flowType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeBool}}, nil
	}
	if callee == "StateHistory" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'StateHistory' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'StateHistory' expects 1 argument, got %d", len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if flowType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !flowType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'StateHistory' argument 1 expects FlowInstance<T>, got %s", flowType.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "ResumeTarget" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'ResumeTarget' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'ResumeTarget' expects 1 argument, got %d", len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if flowType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !flowType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'ResumeTarget' argument 1 expects FlowInstance<T>, got %s", flowType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "BoardSnapshot" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'BoardSnapshot' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'BoardSnapshot' expects 1 argument, got %d", len(arguments))
		}
		flowType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if flowType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !flowType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'BoardSnapshot' argument 1 expects FlowInstance<T>, got %s", flowType.ValueType)
		}
		if flowType.ValueType.FlowIdentity == "" {
			return ExprType{}, fmt.Errorf("BoardSnapshot currently requires a concrete flow instance; flow identity metadata was not preserved for this value")
		}
		flowSignature, ok := c.flows[flowType.ValueType.FlowIdentity]
		if !ok {
			return ExprType{}, fmt.Errorf("internal error: missing flow metadata for '%s'", flowType.ValueType.FlowIdentity)
		}
		if flowSignature.boardType == nil {
			return ExprType{}, fmt.Errorf("flow %s has no board; BoardSnapshot requires a flow with a declared board", flowType.ValueType.FlowIdentity)
		}
		return ExprType{ValueType: *flowSignature.boardType, Fallible: true}, nil
	}
	if callee == "UIText" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIText' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'UIText' expects 1 argument, got %d", len(arguments))
		}
		contentType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if contentType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if contentType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'UIText' argument 1 expects String, got %s", contentType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeUI}}, nil
	}
	if callee == "UIButton" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIButton' does not accept type arguments")
		}
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function 'UIButton' expects 3 arguments, got %d", len(arguments))
		}
		labelType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if labelType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if labelType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'UIButton' argument 1 expects String, got %s", labelType.ValueType)
		}
		eventType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if eventType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if eventType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'UIButton' argument 2 expects String, got %s", eventType.ValueType)
		}
		enabledType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if enabledType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if enabledType.ValueType != (Type{Base: BaseTypeBool}) {
			return ExprType{}, fmt.Errorf("function 'UIButton' argument 3 expects Bool, got %s", enabledType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeUI}}, nil
	}
	if callee == "FormatFloat" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'FormatFloat' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'FormatFloat' expects 2 arguments, got %d", len(arguments))
		}
		valueType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isRealNumericScalar(valueType.ValueType) || valueType.ValueType.Base != BaseTypeFloat {
			return ExprType{}, fmt.Errorf("function 'FormatFloat' argument 1 expects Float, got %s", valueType.ValueType)
		}
		precisionType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if precisionType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if precisionType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'FormatFloat' argument 2 expects Int, got %s", precisionType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "Float" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Float' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Float' expects 1 argument, got %d", len(arguments))
		}
		valueType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if valueType.ValueType.Base != BaseTypeInt || valueType.ValueType.Name != "" || valueType.ValueType.IsArray || valueType.ValueType.IsVector || valueType.ValueType.IsMatrix || valueType.ValueType.IsFunction || valueType.ValueType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'Float' argument 1 expects Int, got %s", valueType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat, Dimension: valueType.ValueType.Dimension}}, nil
	}
	if callee == "Clamp01" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Clamp01' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Clamp01' expects 1 argument, got %d", len(arguments))
		}
		valueType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if valueType.ValueType != (Type{Base: BaseTypeFloat}) {
			return ExprType{}, fmt.Errorf("function 'Clamp01' argument 1 expects Float, got %s", valueType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	}
	if callee == "StringFrom" {
		if len(typeArguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'String.From' requires an explicit type argument, e.g. String.From<Int>(value)")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'String.From' expects 1 argument, got %d", len(arguments))
		}
		targetType, err := c.resolveNonReturnType(typeArguments[0])
		if err != nil {
			return ExprType{}, err
		}
		valueType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		switch targetType {
		case Type{Base: BaseTypeInt}, Type{Base: BaseTypeFloat}, Type{Base: BaseTypeBool}, Type{Base: BaseTypeString}:
			if valueType.ValueType != targetType {
				return ExprType{}, fmt.Errorf("function 'String.From' argument 1 expects %s, got %s", targetType, valueType.ValueType)
			}
			return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
		default:
			return ExprType{}, fmt.Errorf("String.From<T> supports Int, Float, Bool, and String in M0")
		}
	}
	if callee == "ToString" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'ToString' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'ToString' expects 1 argument, got %d", len(arguments))
		}
		valueType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		switch valueType.ValueType {
		case Type{Base: BaseTypeInt}, Type{Base: BaseTypeFloat}, Type{Base: BaseTypeBool}:
			return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
		default:
			return ExprType{}, fmt.Errorf("function 'ToString' argument 1 expects Int, Float, or Bool, got %s", valueType.ValueType)
		}
	}
	if callee == "Contains" || callee == "StartsWith" || callee == "EndsWith" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		textType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if textType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if textType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, textType.ValueType)
		}
		partType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if partType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if partType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, partType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeBool}}, nil
	}
	if callee == "Trim" || callee == "Lower" || callee == "Upper" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		textType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if textType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if textType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, textType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "Join" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Join' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'Join' expects 2 arguments, got %d", len(arguments))
		}
		partsType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if partsType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if partsType.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
			return ExprType{}, fmt.Errorf("function 'Join' argument 1 expects String[], got %s", partsType.ValueType)
		}
		sepType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if sepType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if sepType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'Join' argument 2 expects String, got %s", sepType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "StringByteLength" || callee == "StringRuneCount" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		textType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if textType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, textType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	}
	if callee == "StringTrim" || callee == "StringEscapeJSON" || callee == "StringQuoteJSON" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		textType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if textType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, textType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "StringSplitLines" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'StringSplitLines' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'StringSplitLines' expects 1 argument, got %d", len(arguments))
		}
		textType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if textType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'StringSplitLines' argument 1 expects String, got %s", textType.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "StringContains" || callee == "StringStartsWith" || callee == "StringEndsWith" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		for i := 0; i < 2; i++ {
			tp, err := c.checkExpr(scope, arguments[i], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if tp.ValueType != (Type{Base: BaseTypeString}) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects String, got %s", callee, i+1, tp.ValueType)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeBool}}, nil
	}
	if callee == "StringConcat" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'StringConcat' does not accept type arguments")
		}
		return c.checkSingleStringArrayArgBuiltin(scope, "StringConcat", arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeString}})
	}
	if callee == "StringJoin" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'StringJoin' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'StringJoin' expects 2 arguments, got %d", len(arguments))
		}
		partsType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		sepType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if partsType.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
			return ExprType{}, fmt.Errorf("function 'StringJoin' argument 1 expects String[], got %s", partsType.ValueType)
		}
		if sepType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'StringJoin' argument 2 expects String, got %s", sepType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "StringReplaceAll" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'StringReplaceAll' does not accept type arguments")
		}
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function 'StringReplaceAll' expects 3 arguments, got %d", len(arguments))
		}
		for i := 0; i < 3; i++ {
			tp, err := c.checkExpr(scope, arguments[i], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if tp.ValueType != (Type{Base: BaseTypeString}) {
				return ExprType{}, fmt.Errorf("function 'StringReplaceAll' argument %d expects String, got %s", i+1, tp.ValueType)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "MarkdownEscapeText" || callee == "MarkdownEscapeTableCell" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		t, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if t.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, t.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "MarkdownH1" || callee == "MarkdownH2" || callee == "MarkdownH3" || callee == "MarkdownParagraph" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		t, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if t.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, t.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownBlank" || callee == "MarkdownHorizontalRule" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 0 {
			return ExprType{}, fmt.Errorf("function '%s' expects 0 arguments, got %d", callee, len(arguments))
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownBullets" || callee == "MarkdownNumbered" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		t, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if t.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String[], got %s", callee, t.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownCodeBlock" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'MarkdownCodeBlock' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'MarkdownCodeBlock' expects 2 arguments, got %d", len(arguments))
		}
		a, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		b, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if a.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'MarkdownCodeBlock' argument 1 expects String, got %s", a.ValueType)
		}
		if b.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
			return ExprType{}, fmt.Errorf("function 'MarkdownCodeBlock' argument 2 expects String[], got %s", b.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownCallout" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'MarkdownCallout' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'MarkdownCallout' expects 2 arguments, got %d", len(arguments))
		}
		a, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		b, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if a.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'MarkdownCallout' argument 1 expects String, got %s", a.ValueType)
		}
		if b.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
			return ExprType{}, fmt.Errorf("function 'MarkdownCallout' argument 2 expects String[], got %s. Markdown.Callout expects a String[] list of lines; use [\"text\"] for a single-line callout", b.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownImage" || callee == "MarkdownFigure" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		for i := 0; i < 2; i++ {
			t, err := c.checkExpr(scope, arguments[i], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if t.ValueType != (Type{Base: BaseTypeString}) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects String, got %s", callee, i+1, t.ValueType)
			}
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownKeyValueTable" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'MarkdownKeyValueTable' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'MarkdownKeyValueTable' expects 2 arguments, got %d. Markdown.KeyValueTable expects two arrays: keys and values. Example: Markdown.KeyValueTable([\"sampleRate\"], [\"2000\"])", len(arguments))
		}
		for i := 0; i < 2; i++ {
			t, err := c.checkExpr(scope, arguments[i], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if t.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
				return ExprType{}, fmt.Errorf("function 'MarkdownKeyValueTable' argument %d expects String[], got %s", i+1, t.ValueType)
			}
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownReport" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'MarkdownReport' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'MarkdownReport' expects 1 argument, got %d", len(arguments))
		}
		t, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if t.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 2) {
			return ExprType{}, fmt.Errorf("function 'MarkdownReport' argument 1 expects String[][], got %s", t.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownSection" || callee == "MarkdownSubsection" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		t1, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		t2, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if t1.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, t1.ValueType)
		}
		if t2.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 2) {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String[][], got %s", callee, t2.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "MarkdownTable" || callee == "MarkdownTableWithColumns" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if (callee == "MarkdownTable" && len(arguments) != 1) || (callee == "MarkdownTableWithColumns" && len(arguments) != 2) {
			return ExprType{}, fmt.Errorf("function '%s' arity mismatch", callee)
		}
		t, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if t.ValueType.Name == "" {
			if t.ValueType == withArrayDepth(Type{Base: BaseTypeString}, 2) {
				return ExprType{}, fmt.Errorf("function '%s' argument 1 expects a columnar record of String[] fields, got %s. For row-major data, convert to a columnar record first or use Markdown.KeyValueTable for scalar metadata", callee, t.ValueType)
			}
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects a columnar record of String[] fields, got %s", callee, t.ValueType)
		}
		if callee == "MarkdownTableWithColumns" {
			c2, err := c.checkExpr(scope, arguments[1], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if c2.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
				return ExprType{}, fmt.Errorf("function 'MarkdownTableWithColumns' argument 2 expects String[], got %s", c2.ValueType)
			}
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "Idx" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Idx' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Idx' expects 1 argument, got %d", len(arguments))
		}
		nameType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if nameType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if nameType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'Idx' argument 1 expects String, got %s", nameType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeIndex}}, nil
	}
	if callee == "PrometheusMatMul" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'PrometheusMatMul' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'PrometheusMatMul' expects 2 arguments, got %d", len(arguments))
		}
		leftType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if leftType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		rightType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if rightType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		floatMatrix := Type{Base: BaseTypeFloat, IsMatrix: true}
		if leftType.ValueType != floatMatrix {
			return ExprType{}, fmt.Errorf("function 'PrometheusMatMul' argument 1 expects Matrix<Float>, got %s", leftType.ValueType)
		}
		if rightType.ValueType != floatMatrix {
			return ExprType{}, fmt.Errorf("function 'PrometheusMatMul' argument 2 expects Matrix<Float>, got %s", rightType.ValueType)
		}
		return ExprType{ValueType: floatMatrix}, nil
	}

	if callee == "Vector.tabulate" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Vector.tabulate' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'Vector.tabulate' expects 2 arguments, got %d", len(arguments))
		}
		lengthType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if lengthType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if lengthType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'Vector.tabulate' argument 1 expects Int, got %s", lengthType.ValueType)
		}
		callbackType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if callbackType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !callbackType.ValueType.IsFunction {
			return ExprType{}, fmt.Errorf("function 'Vector.tabulate' argument 2 expects function (Int) -> T, got %s", callbackType.ValueType)
		}
		signature, ok := c.functionTypes[callbackType.ValueType.FunctionSignature]
		if !ok {
			return ExprType{}, fmt.Errorf("internal error: missing function type metadata for %s", callbackType.ValueType.FunctionSignature)
		}
		if len(signature.parameters) != 1 || signature.parameters[0] != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'Vector.tabulate' argument 2 expects function (Int) -> T, got %s", callbackType.ValueType)
		}
		if !isNumericBaseType(signature.returnType.Base) || signature.returnType.IsArray || signature.returnType.IsVector || signature.returnType.IsMatrix || signature.returnType.IsFunction || signature.returnType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'Vector.tabulate' callback must return numeric scalar value, got %s", signature.returnType)
		}
		return ExprType{ValueType: Type{Base: signature.returnType.Base, Dimension: signature.returnType.Dimension, IsVector: true}}, nil
	}

	if callee == "Matrix.tabulate" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Matrix.tabulate' does not accept type arguments")
		}
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function 'Matrix.tabulate' expects 3 arguments, got %d", len(arguments))
		}
		for idx := 0; idx < 2; idx++ {
			dimType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if dimType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if dimType.ValueType != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("function 'Matrix.tabulate' argument %d expects Int, got %s", idx+1, dimType.ValueType)
			}
		}
		callbackType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if callbackType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !callbackType.ValueType.IsFunction {
			return ExprType{}, fmt.Errorf("function 'Matrix.tabulate' argument 3 expects function (Int, Int) -> T, got %s", callbackType.ValueType)
		}
		signature, ok := c.functionTypes[callbackType.ValueType.FunctionSignature]
		if !ok {
			return ExprType{}, fmt.Errorf("internal error: missing function type metadata for %s", callbackType.ValueType.FunctionSignature)
		}
		if len(signature.parameters) != 2 || signature.parameters[0] != (Type{Base: BaseTypeInt}) || signature.parameters[1] != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'Matrix.tabulate' argument 3 expects function (Int, Int) -> T, got %s", callbackType.ValueType)
		}
		if !isNumericBaseType(signature.returnType.Base) || signature.returnType.IsArray || signature.returnType.IsVector || signature.returnType.IsMatrix || signature.returnType.IsFunction || signature.returnType.IsFlowInstance {
			return ExprType{}, fmt.Errorf("function 'Matrix.tabulate' callback must return numeric scalar value, got %s", signature.returnType)
		}
		return ExprType{ValueType: Type{Base: signature.returnType.Base, Dimension: signature.returnType.Dimension, IsMatrix: true}}, nil
	}
	if callee == "Matrix.zeros" {
		if len(typeArguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Matrix.zeros' expects 1 type arguments, got %d", len(typeArguments))
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'Matrix.zeros' expects 2 arguments, got %d", len(arguments))
		}
		for idx := 0; idx < 2; idx++ {
			dimType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if dimType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if dimType.ValueType != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("function 'Matrix.zeros' argument %d expects Int, got %s", idx+1, dimType.ValueType)
			}
		}
		elemType, err := c.resolveType(typeArguments[0], false)
		if err != nil {
			return ExprType{}, err
		}
		if !isNumericBaseType(elemType.Base) || elemType.IsArray || elemType.IsVector || elemType.IsMatrix {
			return ExprType{}, fmt.Errorf("function 'Matrix.zeros' type argument must be numeric scalar, got %s", elemType)
		}
		return ExprType{ValueType: Type{Base: elemType.Base, Dimension: elemType.Dimension, IsMatrix: true}}, nil
	}
	if callee == "Matrix.fill" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Matrix.fill' does not accept type arguments")
		}
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function 'Matrix.fill' expects 3 arguments, got %d", len(arguments))
		}
		for idx := 0; idx < 2; idx++ {
			dimType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if dimType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if dimType.ValueType != (Type{Base: BaseTypeInt}) {
				return ExprType{}, fmt.Errorf("function 'Matrix.fill' argument %d expects Int, got %s", idx+1, dimType.ValueType)
			}
		}
		valueType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isNumericBaseType(valueType.ValueType.Base) || valueType.ValueType.IsArray || valueType.ValueType.IsVector || valueType.ValueType.IsMatrix {
			return ExprType{}, fmt.Errorf("function 'Matrix.fill' argument 3 expects numeric scalar, got %s", valueType.ValueType)
		}
		return ExprType{ValueType: Type{Base: valueType.ValueType.Base, Dimension: valueType.ValueType.Dimension, IsMatrix: true}}, nil
	}
	if callee == "Matrix.identity" {
		if len(typeArguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Matrix.identity' expects 1 type arguments, got %d", len(typeArguments))
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Matrix.identity' expects 1 argument, got %d", len(arguments))
		}
		sizeType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if sizeType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if sizeType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'Matrix.identity' argument 1 expects Int, got %s", sizeType.ValueType)
		}
		elemType, err := c.resolveType(typeArguments[0], false)
		if err != nil {
			return ExprType{}, err
		}
		if !isNumericBaseType(elemType.Base) || elemType.IsArray || elemType.IsVector || elemType.IsMatrix {
			return ExprType{}, fmt.Errorf("function 'Matrix.identity' type argument must be numeric scalar, got %s", elemType)
		}
		return ExprType{ValueType: Type{Base: elemType.Base, Dimension: elemType.Dimension, IsMatrix: true}}, nil
	}
	if callee == "EinMul" || callee == "EinAdd" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 6 {
			return ExprType{}, fmt.Errorf("function '%s' expects 6 arguments, got %d", callee, len(arguments))
		}
		leftType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if leftType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		rightType, err := c.checkExpr(scope, arguments[3], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if rightType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !leftType.ValueType.IsMatrix {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Matrix, got %s", callee, leftType.ValueType)
		}
		if !rightType.ValueType.IsMatrix {
			return ExprType{}, fmt.Errorf("function '%s' argument 4 expects Matrix, got %s", callee, rightType.ValueType)
		}
		for idx := 1; idx <= 2; idx++ {
			indexType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if indexType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if indexType.ValueType != (Type{Base: BaseTypeIndex}) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects Index, got %s", callee, idx+1, indexType.ValueType)
			}
		}
		for idx := 4; idx <= 5; idx++ {
			indexType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if indexType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if indexType.ValueType != (Type{Base: BaseTypeIndex}) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects Index, got %s", callee, idx+1, indexType.ValueType)
			}
		}

		leftScalar := Type{Base: leftType.ValueType.Base, Dimension: leftType.ValueType.Dimension}
		rightScalar := Type{Base: rightType.ValueType.Base, Dimension: rightType.ValueType.Dimension}
		op := "*"
		if callee == "EinAdd" {
			op = "+"
		}
		resultScalar, err := c.checkBinaryExpr(op, leftScalar, rightScalar)
		if err != nil {
			return ExprType{}, err
		}
		return ExprType{ValueType: Type{Base: resultScalar.Base, Dimension: resultScalar.Dimension, IsMatrix: true}}, nil
	}
	if callee == "Trace" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Trace' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Trace' expects 1 argument, got %d", len(arguments))
		}
		matrixType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if matrixType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !matrixType.ValueType.IsMatrix {
			return ExprType{}, fmt.Errorf("function 'Trace' argument 1 expects Matrix, got %s", matrixType.ValueType)
		}
		return ExprType{ValueType: Type{Base: matrixType.ValueType.Base, Dimension: matrixType.ValueType.Dimension}}, nil
	}
	if callee == "Grad" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Grad' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Grad' expects 1 argument, got %d", len(arguments))
		}
		operandType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if operandType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isNumericBaseType(operandType.ValueType.Base) || operandType.ValueType.IsArray {
			return ExprType{}, fmt.Errorf("function 'Grad' argument 1 expects numeric Scalar or Vector, got %s", operandType.ValueType)
		}
		if operandType.ValueType.IsVector {
			return ExprType{ValueType: Type{Base: operandType.ValueType.Base, Dimension: operandType.ValueType.Dimension, IsMatrix: true}}, nil
		}
		if operandType.ValueType.IsMatrix {
			return ExprType{}, fmt.Errorf("function 'Grad' argument 1 expects numeric Scalar or Vector, got %s", operandType.ValueType)
		}
		return ExprType{ValueType: Type{Base: operandType.ValueType.Base, Dimension: operandType.ValueType.Dimension, IsVector: true}}, nil
	}
	if callee == "Div" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'Div' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Div' expects 1 argument, got %d", len(arguments))
		}
		operandType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if operandType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isNumericBaseType(operandType.ValueType.Base) || operandType.ValueType.IsArray || (!operandType.ValueType.IsVector && !operandType.ValueType.IsMatrix) {
			return ExprType{}, fmt.Errorf("function 'Div' argument 1 expects numeric Vector or Matrix, got %s", operandType.ValueType)
		}
		if operandType.ValueType.IsMatrix {
			return ExprType{ValueType: Type{Base: operandType.ValueType.Base, Dimension: operandType.ValueType.Dimension, IsVector: true}}, nil
		}
		return ExprType{ValueType: Type{Base: operandType.ValueType.Base, Dimension: operandType.ValueType.Dimension}}, nil
	}
	if callee == "SymGrad" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'SymGrad' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'SymGrad' expects 1 argument, got %d", len(arguments))
		}
		operandType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if operandType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isNumericBaseType(operandType.ValueType.Base) || operandType.ValueType.IsArray || !operandType.ValueType.IsVector {
			return ExprType{}, fmt.Errorf("function 'SymGrad' argument 1 expects numeric Vector, got %s", operandType.ValueType)
		}
		return ExprType{ValueType: Type{Base: operandType.ValueType.Base, Dimension: operandType.ValueType.Dimension, IsMatrix: true}}, nil
	}
	if callee == "UIColumn" || callee == "UIRow" || callee == "UICanvas" || callee == "UIGrid" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		anyChildren := uiOf(uiMessageAny, 1)
		childrenType, err := c.checkExprWithExpected(scope, arguments[0], ctx, &anyChildren)
		if err != nil {
			return ExprType{}, err
		}
		if childrenType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isUIShape(childrenType.ValueType, 1) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects UI[], got %s", callee, childrenType.ValueType)
		}
		return ExprType{ValueType: uiOf(childrenType.ValueType.UIMessage, 0)}, nil
	}

	if callee == "UIStyleNode" {
		// UIStyleNode(node: UI, colors: Int[], borderWidth: Int<px>, radius: Int<px>) -> UI
		// colors holds background, foreground and border RGBA channels (12
		// Ints). Libraries/UI `Styled` is the public surface.
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIStyleNode' does not accept type arguments")
		}
		if len(arguments) != 4 {
			return ExprType{}, fmt.Errorf("function 'UIStyleNode' expects 4 arguments, got %d", len(arguments))
		}
		want := []struct {
			ok   func(Type) bool
			name string
		}{
			{func(t Type) bool { return isUIShape(t, 0) }, "UI"},
			{func(t Type) bool {
				return t.Base == BaseTypeInt && t.IsArray && t.ArrayDepth == 1 && t.Dimension == (Type{}).Dimension
			}, "Int[]"},
			{func(t Type) bool { return t == Type{Base: BaseTypeInt, Dimension: uiPixelDimension} }, "Int<px>"},
			{func(t Type) bool { return t == Type{Base: BaseTypeInt, Dimension: uiPixelDimension} }, "Int<px>"},
		}
		message := uiMessageNone
		for idx, w := range want {
			argType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if argType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if !w.ok(argType.ValueType) {
				return ExprType{}, fmt.Errorf("function 'UIStyleNode' argument %d expects %s, got %s", idx+1, w.name, argType.ValueType)
			}
			if idx == 0 {
				message = argType.ValueType.UIMessage
			}
		}
		return ExprType{ValueType: uiOf(message, 0)}, nil
	}
	if callee == "UIPlaceSpan" || callee == "UIRegion" || callee == "UIArrange" {
		return c.checkUIPlacementCall(scope, callee, typeArguments, arguments, ctx)
	}
	if callee == "UIStack" || callee == "UISizing" || callee == "UINudge" || callee == "UIKeyed" || callee == "UIGridMatrix" || callee == "UISkip" || callee == "UISpan" || callee == "UIButtonMsg" || callee == "UITextWith" || callee == "UICheckbox" || callee == "UITextField" || callee == "UISlider" || callee == "UIStyleStates" {
		return c.checkUISugarCall(scope, callee, typeArguments, arguments, ctx)
	}
	if callee == "UISpacer" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UISpacer' does not accept type arguments")
		}
		if len(arguments) != 0 {
			return ExprType{}, fmt.Errorf("function 'UISpacer' expects 0 arguments, got %d", len(arguments))
		}
		return ExprType{ValueType: Type{Base: BaseTypeUI}}, nil
	}
	if callee == "UIGridRows" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIGridRows' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'UIGridRows' expects 1 argument, got %d", len(arguments))
		}
		anyRows := uiOf(uiMessageAny, 2)
		rowsType, err := c.checkExprWithExpected(scope, arguments[0], ctx, &anyRows)
		if err != nil {
			return ExprType{}, err
		}
		if !isUIShape(rowsType.ValueType, 2) {
			return ExprType{}, fmt.Errorf("function 'UIGridRows' argument 1 expects UI[][], got %s", rowsType.ValueType)
		}
		return ExprType{ValueType: uiOf(rowsType.ValueType.UIMessage, 0)}, nil
	}
	if callee == "UIPlaceAbsolute" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIPlaceAbsolute' does not accept type arguments")
		}
		if len(arguments) != 6 {
			return ExprType{}, fmt.Errorf("function 'UIPlaceAbsolute' expects 6 arguments, got %d", len(arguments))
		}
		for idx := 0; idx < 4; idx++ {
			valueType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if valueType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if valueType.ValueType != (Type{Base: BaseTypeFloat, Dimension: uiPixelDimension}) && valueType.ValueType != (Type{Base: BaseTypeFloat}) {
				return ExprType{}, fmt.Errorf("function 'UIPlaceAbsolute' argument %d expects Float<px>, got %s", idx+1, valueType.ValueType)
			}
		}
		childType, err := c.checkExpr(scope, arguments[4], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if childType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isUIShape(childType.ValueType, 0) {
			return ExprType{}, fmt.Errorf("function 'UIPlaceAbsolute' argument 5 expects UI, got %s", childType.ValueType)
		}
		childMessage := childType.ValueType.UIMessage
		zType, err := c.checkExpr(scope, arguments[5], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if zType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if zType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'UIPlaceAbsolute' argument 6 expects Int, got %s", zType.ValueType)
		}
		return ExprType{ValueType: uiOf(childMessage, 0)}, nil
	}
	if callee == "UIPlaceAnchored" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIPlaceAnchored' does not accept type arguments")
		}
		if len(arguments) != 6 {
			return ExprType{}, fmt.Errorf("function 'UIPlaceAnchored' expects 6 arguments, got %d", len(arguments))
		}
		for idx := 0; idx < 4; idx++ {
			valueType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if valueType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if valueType.ValueType != (Type{Base: BaseTypeFloat, Dimension: uiAnchorDimension}) && valueType.ValueType != (Type{Base: BaseTypeFloat}) {
				return ExprType{}, fmt.Errorf("function 'UIPlaceAnchored' argument %d expects Float<ui>, got %s", idx+1, valueType.ValueType)
			}
		}
		childType, err := c.checkExpr(scope, arguments[4], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if childType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isUIShape(childType.ValueType, 0) {
			return ExprType{}, fmt.Errorf("function 'UIPlaceAnchored' argument 5 expects UI, got %s", childType.ValueType)
		}
		childMessage := childType.ValueType.UIMessage
		zType, err := c.checkExpr(scope, arguments[5], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if zType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if zType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'UIPlaceAnchored' argument 6 expects Int, got %s", zType.ValueType)
		}
		return ExprType{ValueType: uiOf(childMessage, 0)}, nil
	}
	if callee == "UIMount" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIMount' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'UIMount' expects 1 argument, got %d", len(arguments))
		}
		rootType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if rootType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isUIShape(rootType.ValueType, 0) {
			return ExprType{}, fmt.Errorf("function 'UIMount' argument 1 expects UI, got %s", rootType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	}
	if callee == "UIPatch" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIPatch' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'UIPatch' expects 2 arguments, got %d", len(arguments))
		}
		mountType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if mountType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if mountType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'UIPatch' argument 1 expects Int, got %s", mountType.ValueType)
		}
		rootType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if rootType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isUIShape(rootType.ValueType, 0) {
			return ExprType{}, fmt.Errorf("function 'UIPatch' argument 2 expects UI, got %s", rootType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	}
	if callee == "UIUnmount" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIUnmount' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'UIUnmount' expects 1 argument, got %d", len(arguments))
		}
		mountType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if mountType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if mountType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'UIUnmount' argument 1 expects Int, got %s", mountType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	}
	if callee == "UIEmit" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIEmit' does not accept type arguments")
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function 'UIEmit' expects 2 arguments, got %d", len(arguments))
		}
		mountType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if mountType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if mountType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'UIEmit' argument 1 expects Int, got %s", mountType.ValueType)
		}
		eventType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if eventType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if eventType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'UIEmit' argument 2 expects String, got %s", eventType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true}, nil
	}
	if callee == "UIDrainEvents" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UIDrainEvents' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'UIDrainEvents' expects 1 argument, got %d", len(arguments))
		}
		mountType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if mountType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if mountType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'UIDrainEvents' argument 1 expects Int, got %s", mountType.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1)}, nil
	}
	if callee == "UISignature" {
		if len(typeArguments) > 0 {
			return ExprType{}, fmt.Errorf("function 'UISignature' does not accept type arguments")
		}
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'UISignature' expects 1 argument, got %d", len(arguments))
		}
		rootType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if rootType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isUIShape(rootType.ValueType, 0) {
			return ExprType{}, fmt.Errorf("function 'UISignature' argument 1 expects UI, got %s", rootType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "FFT" {
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'FFT' expects 1 argument, got %d", len(arguments))
		}
		argumentType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if argumentType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if argumentType.ValueType != withArrayDepth(Type{Base: BaseTypeComplex}, 1) {
			return ExprType{}, fmt.Errorf("function 'FFT' argument 1 expects Complex[], got %s", argumentType.ValueType)
		}
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeComplex}, 1), Fallible: true}, nil
	}

	if len(typeArguments) > 0 {
		return ExprType{}, fmt.Errorf("function '%s' does not accept type arguments", callee)
	}

	if callee == "Pi" || callee == "E" {
		if len(arguments) != 0 {
			return ExprType{}, fmt.Errorf("function '%s' expects 0 arguments, got %d", callee, len(arguments))
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	}
	if callee == "I" {
		if len(arguments) != 0 {
			return ExprType{}, fmt.Errorf("function '%s' expects 0 arguments, got %d", callee, len(arguments))
		}
		return ExprType{ValueType: Type{Base: BaseTypeComplex}}, nil
	}
	if callee == "Complex" {
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		for idx, argument := range arguments {
			argumentType, err := c.checkExpr(scope, argument, ctx)
			if err != nil {
				return ExprType{}, err
			}
			if argumentType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if !isRealNumericScalar(argumentType.ValueType) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects Int or Float, got %s", callee, idx+1, argumentType.ValueType)
			}
			if !argumentType.ValueType.Dimension.IsDimensionless() {
				return ExprType{}, fmt.Errorf("%s requires dimensionless input", callee)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeComplex}}, nil
	}
	if callee == "ComplexPolar" {
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		for idx, argument := range arguments {
			argumentType, err := c.checkExpr(scope, argument, ctx)
			if err != nil {
				return ExprType{}, err
			}
			if argumentType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if !isRealNumericScalar(argumentType.ValueType) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects Int or Float, got %s", callee, idx+1, argumentType.ValueType)
			}
			if !argumentType.ValueType.Dimension.IsDimensionless() {
				return ExprType{}, fmt.Errorf("%s requires dimensionless input", callee)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeComplex}}, nil
	}
	if callee == "Require" {
		if len(arguments) < 1 || len(arguments) > 2 {
			return ExprType{}, fmt.Errorf("compile-time function 'Require' expects 1 or 2 arguments, got %d", len(arguments))
		}
		conditionType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if conditionType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if conditionType.ValueType != (Type{Base: BaseTypeBool}) {
			return ExprType{}, fmt.Errorf("function 'Require' argument 1 expects Bool, got %s", conditionType.ValueType)
		}
		if len(arguments) == 2 {
			messageType, err := c.checkExpr(scope, arguments[1], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if messageType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if messageType.ValueType != (Type{Base: BaseTypeString}) {
				return ExprType{}, fmt.Errorf("function 'Require' argument 2 expects String, got %s", messageType.ValueType)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeVoid}}, nil
	}
	if callee == "Atan2" {
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		for idx, argument := range arguments {
			argumentType, err := c.checkExpr(scope, argument, ctx)
			if err != nil {
				return ExprType{}, err
			}
			if argumentType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if !isRealNumericScalar(argumentType.ValueType) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects Int or Float, got %s", callee, idx+1, argumentType.ValueType)
			}
			if !argumentType.ValueType.Dimension.IsDimensionless() {
				return ExprType{}, fmt.Errorf("%s requires dimensionless input", callee)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	}
	if callee == "Pow" {
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		for idx, argument := range arguments {
			argumentType, err := c.checkExpr(scope, argument, ctx)
			if err != nil {
				return ExprType{}, err
			}
			if argumentType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if !isRealNumericScalar(argumentType.ValueType) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects Int or Float, got %s", callee, idx+1, argumentType.ValueType)
			}
			if !argumentType.ValueType.Dimension.IsDimensionless() {
				return ExprType{}, fmt.Errorf("%s requires dimensionless input", callee)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	}

	if len(arguments) != 1 {
		return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
	}

	argumentType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if argumentType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}

	switch callee {
	case "Print":
		if isPrintableType(argumentType.ValueType) {
			return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
		}
		return ExprType{}, fmt.Errorf("function 'Print' argument 1 has unsupported type %s", argumentType.ValueType)
	case "Len":
		if argumentType.ValueType == (Type{Base: BaseTypeString}) {
			return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
		}
		if argumentType.ValueType == (Type{Base: BaseTypeBytes}) {
			return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
		}
		if table, ok := c.lookupRecord(argumentType.ValueType.Name); ok && table.isTable && !argumentType.ValueType.IsArray {
			return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
		}
		if !argumentType.ValueType.IsArray && !argumentType.ValueType.IsVector {
			return ExprType{}, fmt.Errorf("function 'Len' argument 1 expects String, Bytes, array type, or Vector, got %s", argumentType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	case "Abs":
		if isRealNumericScalar(argumentType.ValueType) {
			return ExprType{ValueType: argumentType.ValueType}, nil
		}
		if isComplexScalar(argumentType.ValueType) {
			return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
		}
		return ExprType{}, fmt.Errorf("function 'Abs' argument 1 expects Int, Float, or Complex, got %s", argumentType.ValueType)
	case "Real", "Imag", "Arg":
		if !isComplexScalar(argumentType.ValueType) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Complex, got %s", callee, argumentType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	case "Conj":
		if !isComplexScalar(argumentType.ValueType) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Complex, got %s", callee, argumentType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeComplex}}, nil
	case "Sqrt":
		if !isRealNumericScalar(argumentType.ValueType) {
			return ExprType{}, fmt.Errorf("function 'Sqrt' argument 1 expects Int or Float, got %s", argumentType.ValueType)
		}
		if !argumentType.ValueType.Dimension.CanSqrt() {
			return ExprType{}, fmt.Errorf("Sqrt requires even dimension exponents")
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat, Dimension: argumentType.ValueType.Dimension.Sqrt()}}, nil
	case "Sin", "Cos", "Tan":
		if !isRealNumericScalar(argumentType.ValueType) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int or Float, got %s", callee, argumentType.ValueType)
		}
		if !argumentType.ValueType.Dimension.IsDimensionless() {
			return ExprType{}, fmt.Errorf("%s requires dimensionless input", callee)
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	case "Asin", "Acos":
		if !isRealNumericScalar(argumentType.ValueType) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int or Float, got %s", callee, argumentType.ValueType)
		}
		if !argumentType.ValueType.Dimension.IsDimensionless() {
			return ExprType{}, fmt.Errorf("%s requires dimensionless input", callee)
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	case "Exp", "Ln":
		if isComplexScalar(argumentType.ValueType) {
			return ExprType{ValueType: Type{Base: BaseTypeComplex}}, nil
		}
		if !isRealNumericScalar(argumentType.ValueType) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, Float, or Complex, got %s", callee, argumentType.ValueType)
		}
		if !argumentType.ValueType.Dimension.IsDimensionless() {
			return ExprType{}, fmt.Errorf("%s requires dimensionless input", callee)
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	case "Atan", "Log10", "Sinh", "Cosh", "Tanh":
		if !isRealNumericScalar(argumentType.ValueType) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int or Float, got %s", callee, argumentType.ValueType)
		}
		if !argumentType.ValueType.Dimension.IsDimensionless() {
			return ExprType{}, fmt.Errorf("%s requires dimensionless input", callee)
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	case "FloorToInt", "CeilToInt", "RoundToInt":
		if argumentType.ValueType.Base != BaseTypeFloat || argumentType.ValueType.IsArray || argumentType.ValueType.IsVector || argumentType.ValueType.IsMatrix {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Float, got %s", callee, argumentType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	case "BaseValue", "BaseUnit":
		if argumentType.ValueType.Base != BaseTypeFloat || argumentType.ValueType.IsArray || argumentType.ValueType.IsVector || argumentType.ValueType.IsMatrix {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Float, got %s", callee, argumentType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeFloat}}, nil
	default:
		return ExprType{}, fmt.Errorf("unsupported built-in function '%s'", callee)
	}
}

func (c checker) checkXlsxBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	intType := Type{Base: BaseTypeInt}
	stringType := Type{Base: BaseTypeString}
	floatType := Type{Base: BaseTypeFloat}
	switch callee {
	case "XlsxCreateWorkbook":
		if len(arguments) != 0 {
			return ExprType{}, fmt.Errorf("function '%s' expects 0 arguments, got %d", callee, len(arguments))
		}
		return ExprType{ValueType: intType}, nil
	case "XlsxAddSheet":
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		workbookType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if workbookType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if workbookType.ValueType != intType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, got %s", callee, workbookType.ValueType)
		}
		sheetType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if sheetType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if sheetType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, sheetType.ValueType)
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "XlsxSetCellString", "XlsxSetCellFloat":
		if len(arguments) != 4 {
			return ExprType{}, fmt.Errorf("function '%s' expects 4 arguments, got %d", callee, len(arguments))
		}
		workbookType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if workbookType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if workbookType.ValueType != intType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, got %s", callee, workbookType.ValueType)
		}
		sheetType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if sheetType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if sheetType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, sheetType.ValueType)
		}
		cellType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if cellType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if cellType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 3 expects String, got %s", callee, cellType.ValueType)
		}
		valueType, err := c.checkExpr(scope, arguments[3], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if callee == "XlsxSetCellString" && valueType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 4 expects String, got %s", callee, valueType.ValueType)
		}
		if callee == "XlsxSetCellFloat" && valueType.ValueType != floatType && valueType.ValueType != intType {
			return ExprType{}, fmt.Errorf("function '%s' argument 4 expects Int or Float, got %s", callee, valueType.ValueType)
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "XlsxSaveWorkbook":
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		workbookType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if workbookType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if workbookType.ValueType != intType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, got %s", callee, workbookType.ValueType)
		}
		pathType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if pathType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if pathType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, pathType.ValueType)
		}
		if pathLiteral, ok := arguments[1].(ast.StringLiteralExpr); ok && !strings.HasSuffix(pathLiteral.Value, ".xlsx") {
			return ExprType{}, fmt.Errorf("XlsxSaveWorkbook path must end with .xlsx")
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	default:
		return ExprType{}, fmt.Errorf("unsupported built-in function '%s'", callee)
	}
}

func (c checker) checkImageBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	intType := Type{Base: BaseTypeInt}
	pixelIntType := Type{Base: BaseTypeInt, Dimension: uiPixelDimension}
	stringType := Type{Base: BaseTypeString}
	bytesType := Type{Base: BaseTypeBytes}
	if callee == "ImageLoad" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: intType, Fallible: true})
	}
	if callee == "ImageSave" {
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		handleType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if handleType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if handleType.ValueType != intType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, got %s", callee, handleType.ValueType)
		}
		pathType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if pathType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if pathType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, pathType.ValueType)
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	}
	if callee == "ImageEncodePng" {
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		handleType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if handleType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if handleType.ValueType != intType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, got %s", callee, handleType.ValueType)
		}
		return ExprType{ValueType: bytesType, Fallible: true}, nil
	}
	if callee == "ImageWidth" || callee == "ImageHeight" {
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		handleType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if handleType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if handleType.ValueType != intType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, got %s", callee, handleType.ValueType)
		}
		return ExprType{ValueType: pixelIntType}, nil
	}
	if callee == "ImageFormat" {
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		handleType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if handleType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if handleType.ValueType != intType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, got %s", callee, handleType.ValueType)
		}
		return ExprType{ValueType: stringType}, nil
	}
	return ExprType{}, fmt.Errorf("unsupported built-in function '%s'", callee)
}

func (c checker) checkPdfBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	intType := Type{Base: BaseTypeInt}
	pixelIntType := Type{Base: BaseTypeInt, Dimension: uiPixelDimension}
	stringType := Type{Base: BaseTypeString}
	bytesType := Type{Base: BaseTypeBytes}

	switch callee {
	case "PdfNewPage":
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		for idx := 0; idx < 2; idx++ {
			dimType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if dimType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if dimType.ValueType != pixelIntType {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, pixelIntType, dimType.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "PdfDrawText":
		if len(arguments) != 4 {
			return ExprType{}, fmt.Errorf("function '%s' expects 4 arguments, got %d", callee, len(arguments))
		}
		for idx, expected := range []Type{intType, pixelIntType, pixelIntType, stringType} {
			current, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if current.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if current.ValueType != expected {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, expected, current.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "PdfDrawTextStyled":
		if len(arguments) != 8 {
			return ExprType{}, fmt.Errorf("function '%s' expects 8 arguments, got %d", callee, len(arguments))
		}
		expected := []Type{intType, pixelIntType, pixelIntType, stringType, pixelIntType, intType, intType, intType}
		for idx, want := range expected {
			current, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if current.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if current.ValueType != want {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, want, current.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "PdfDrawImage":
		if len(arguments) != 4 {
			return ExprType{}, fmt.Errorf("function '%s' expects 4 arguments, got %d", callee, len(arguments))
		}
		for idx, expected := range []Type{intType, intType, pixelIntType, pixelIntType} {
			current, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if current.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if current.ValueType != expected {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, expected, current.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "PdfDrawImageSized":
		if len(arguments) != 6 {
			return ExprType{}, fmt.Errorf("function '%s' expects 6 arguments, got %d", callee, len(arguments))
		}
		for idx, expected := range []Type{intType, intType, pixelIntType, pixelIntType, pixelIntType, pixelIntType} {
			current, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if current.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if current.ValueType != expected {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, expected, current.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "PdfDrawImageBytes":
		if len(arguments) != 5 {
			return ExprType{}, fmt.Errorf("function '%s' expects 5 arguments, got %d", callee, len(arguments))
		}
		for idx, expected := range []Type{intType, bytesType, stringType, pixelIntType, pixelIntType} {
			current, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if current.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if current.ValueType != expected {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, expected, current.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "PdfDrawImageBytesSized":
		if len(arguments) != 7 {
			return ExprType{}, fmt.Errorf("function '%s' expects 7 arguments, got %d", callee, len(arguments))
		}
		for idx, expected := range []Type{intType, bytesType, stringType, pixelIntType, pixelIntType, pixelIntType, pixelIntType} {
			current, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if current.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if current.ValueType != expected {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, expected, current.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	case "PdfSave":
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		for idx, expected := range []Type{intType, stringType} {
			current, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if current.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if current.ValueType != expected {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, expected, current.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	default:
		return ExprType{}, fmt.Errorf("unsupported built-in function '%s'", callee)
	}
}

func (c checker) checkFileBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	stringType := Type{Base: BaseTypeString}
	bytesType := Type{Base: BaseTypeBytes}
	if callee == "FileReadText" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: stringType, Fallible: true})
	}
	if callee == "FileReadBytes" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: bytesType, Fallible: true})
	}
	if callee == "FileReadLines" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1), Fallible: true})
	}
	if callee == "FileExists" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeBool}})
	}
	if callee == "FileDelete" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true})
	}
	if callee == "FileWriteText" || callee == "FileWriteBytes" || callee == "FileWriteLines" {
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
		}
		pathType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if pathType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if pathType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, pathType.ValueType)
		}
		valueType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if callee == "FileWriteText" && valueType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String, got %s", callee, valueType.ValueType)
		}
		if callee == "FileWriteBytes" && valueType.ValueType != bytesType {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects Bytes, got %s", callee, valueType.ValueType)
		}
		if callee == "FileWriteLines" && valueType.ValueType != (withArrayDepth(Type{Base: BaseTypeString}, 1)) {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String[], got %s", callee, valueType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true}, nil
	}
	return ExprType{}, fmt.Errorf("unsupported built-in function '%s'", callee)
}

func (c checker) checkPathBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if callee == "PathJoin" {
		return c.checkSingleStringArrayArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeString}})
	}
	return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeString}})
}

func (c checker) checkDirectoryBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	switch callee {
	case "DirectoryList":
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1), Fallible: true})
	case "DirectoryMake", "DirectoryMakeAll", "DirectoryRemoveAll":
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true})
	default:
		return ExprType{}, fmt.Errorf("unsupported built-in function '%s'", callee)
	}
}

func (c checker) checkCSVBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	stringType := Type{Base: BaseTypeString}
	stringMatrixType := withArrayDepth(stringType, 2)
	if callee == "CsvRead" || callee == "CsvReadRows" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: stringMatrixType, Fallible: true})
	}
	if callee == "CsvReadTable" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Name: "Csv.Table"}, Fallible: true})
	}
	if callee == "CsvReadMatrix" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeFloat}, 2), Fallible: true})
	}
	if len(arguments) != 2 {
		return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
	}
	pathType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if pathType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if pathType.ValueType != stringType {
		return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, pathType.ValueType)
	}
	rowsType, err := c.checkExpr(scope, arguments[1], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if rowsType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	expectedRowsType := stringMatrixType
	if callee == "CsvWriteMatrix" {
		expectedRowsType = withArrayDepth(Type{Base: BaseTypeFloat}, 2)
	}
	if callee == "CsvWriteTable" {
		expectedRowsType = Type{Name: "Csv.Table"}
	}
	if rowsType.ValueType != expectedRowsType {
		return ExprType{}, fmt.Errorf("function '%s' argument 2 expects %s, got %s", callee, expectedRowsType, rowsType.ValueType)
	}
	return ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true}, nil
}

func (c checker) checkArchiveBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if callee == "ZipListEntries" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1), Fallible: true})
	}
	if callee == "ZipExtractAll" {
		return c.checkTwoStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true})
	}
	if len(arguments) != 2 {
		return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
	}
	pathType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if pathType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if pathType.ValueType != (Type{Base: BaseTypeString}) {
		return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, pathType.ValueType)
	}
	pathsType, err := c.checkExpr(scope, arguments[1], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if pathsType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if pathsType.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
		return ExprType{}, fmt.Errorf("function '%s' argument 2 expects String[], got %s", callee, pathsType.ValueType)
	}
	return ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true}, nil
}

func (c checker) checkCompressionBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	bytesType := Type{Base: BaseTypeBytes}
	if callee == "GzipCompressBytes" || callee == "GzipDecompressBytes" {
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		argType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if argType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if argType.ValueType != bytesType {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Bytes, got %s", callee, argType.ValueType)
		}
		return ExprType{ValueType: bytesType, Fallible: true}, nil
	}
	return c.checkTwoStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true})
}

func (c checker) checkHashBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if callee == "HashSha256Bytes" {
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		argType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if argType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if argType.ValueType != (Type{Base: BaseTypeBytes}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Bytes, got %s", callee, argType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "HashSha256Text" {
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeString}})
	}
	return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeString}, Fallible: true})
}

func (c checker) checkMakeHostBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	processResult := ExprType{ValueType: Type{Name: "ProcessResult"}, Fallible: true}
	envValue := ExprType{ValueType: Type{Name: "EnvValue"}, Fallible: true}
	switch callee {
	case "MakeExecRaw":
		if err := c.requireStringAndStringArrayArgs(scope, callee, arguments, ctx); err != nil {
			return ExprType{}, err
		}
		return processResult, nil
	case "MakeExecInRaw":
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function '%s' expects 3 arguments, got %d", callee, len(arguments))
		}
		for idx, wantArray := range []bool{false, false, true} {
			argType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if argType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			want := Type{Base: BaseTypeString}
			if wantArray {
				want = withArrayDepth(want, 1)
			}
			if argType.ValueType != want {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, want, argType.ValueType)
			}
		}
		return processResult, nil
	case "MakeToolRaw", "MakeReadTextRaw", "MakeHashFileRaw":
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeString}, Fallible: true})
	case "MakeEnvRaw":
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, envValue)
	case "MakeExistsRaw", "MakeIsFileRaw", "MakeIsDirRaw":
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeBool}})
	case "MakeMkdirAllRaw", "MakeRemoveRaw", "MakeModifiedTimeRaw":
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true})
	case "MakeCopyRaw", "MakeWriteTextRaw":
		return c.checkTwoStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeInt}, Fallible: true})
	case "MakeGlobRaw":
		return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1), Fallible: true})
	default:
		return ExprType{}, fmt.Errorf("unknown make host builtin %s", callee)
	}
}

func (c checker) checkRegexBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if callee == "RegexReplaceAll" {
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function '%s' expects 3 arguments, got %d", callee, len(arguments))
		}
		for idx := 0; idx < 3; idx++ {
			argType, err := c.checkExpr(scope, arguments[idx], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if argType.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if argType.ValueType != (Type{Base: BaseTypeString}) {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects String, got %s", callee, idx+1, argType.ValueType)
			}
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}, Fallible: true}, nil
	}
	if err := c.requireTwoStringArgs(scope, callee, arguments, ctx); err != nil {
		return ExprType{}, err
	}
	if callee == "RegexIsMatch" {
		return ExprType{ValueType: Type{Base: BaseTypeBool}, Fallible: true}, nil
	}
	if callee == "RegexFindAll" || callee == "RegexSplit" {
		return ExprType{ValueType: withArrayDepth(Type{Base: BaseTypeString}, 1), Fallible: true}, nil
	}
	return ExprType{}, fmt.Errorf("unsupported built-in function '%s'", callee)
}

func (c checker) checkTimeBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if callee == "TimeNowIso8601" {
		if len(arguments) != 0 {
			return ExprType{}, fmt.Errorf("function '%s' expects 0 arguments, got %d", callee, len(arguments))
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}}, nil
	}
	if callee == "TimeUnixSecondsNow" {
		if len(arguments) != 0 {
			return ExprType{}, fmt.Errorf("function '%s' expects 0 arguments, got %d", callee, len(arguments))
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	}
	if callee == "TimeFormatUnixSecond" {
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
		}
		argType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if argType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if argType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects Int, got %s", callee, argType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeString}, Fallible: true}, nil
	}
	return c.checkSingleStringArgBuiltin(scope, callee, arguments, ctx, ExprType{ValueType: Type{Base: BaseTypeString}, Fallible: true})
}

func (c checker) checkTwoStringArgBuiltin(scope *scope, callee string, arguments []ast.Expr, ctx functionContext, result ExprType) (ExprType, error) {
	if err := c.requireTwoStringArgs(scope, callee, arguments, ctx); err != nil {
		return ExprType{}, err
	}
	return result, nil
}

func (c checker) requireTwoStringArgs(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) error {
	if len(arguments) != 2 {
		return fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
	}
	for idx := 0; idx < 2; idx++ {
		argType, err := c.checkExpr(scope, arguments[idx], ctx)
		if err != nil {
			return err
		}
		if argType.Fallible {
			return fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if argType.ValueType != (Type{Base: BaseTypeString}) {
			return fmt.Errorf("function '%s' argument %d expects String, got %s", callee, idx+1, argType.ValueType)
		}
	}
	return nil
}

func (c checker) requireStringAndStringArrayArgs(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) error {
	if len(arguments) != 2 {
		return fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
	}
	for idx, want := range []Type{{Base: BaseTypeString}, withArrayDepth(Type{Base: BaseTypeString}, 1)} {
		argType, err := c.checkExpr(scope, arguments[idx], ctx)
		if err != nil {
			return err
		}
		if argType.Fallible {
			return fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if argType.ValueType != want {
			return fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+1, want, argType.ValueType)
		}
	}
	return nil
}

func (c checker) checkSingleStringArgBuiltin(scope *scope, callee string, arguments []ast.Expr, ctx functionContext, result ExprType) (ExprType, error) {
	if len(arguments) != 1 {
		return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
	}
	argType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if argType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if argType.ValueType != (Type{Base: BaseTypeString}) {
		return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", callee, argType.ValueType)
	}
	return result, nil
}

func (c checker) checkSingleStringArrayArgBuiltin(scope *scope, callee string, arguments []ast.Expr, ctx functionContext, result ExprType) (ExprType, error) {
	if len(arguments) != 1 {
		return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
	}
	argType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if argType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if argType.ValueType != withArrayDepth(Type{Base: BaseTypeString}, 1) {
		return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String[], got %s", callee, argType.ValueType)
	}
	return result, nil
}

func (c checker) checkLoadOctagonBuiltinCallExpr(scope *scope, callee string, typeArguments []ast.TypeRef, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if len(typeArguments) != 1 {
		return ExprType{}, fmt.Errorf("function '%s' expects 1 type argument, got %d", callee, len(typeArguments))
	}
	if len(arguments) != 1 {
		return ExprType{}, fmt.Errorf("function '%s' expects 1 argument, got %d", callee, len(arguments))
	}

	expectedType, err := c.resolveNonReturnType(typeArguments[0])
	if err != nil {
		return ExprType{}, err
	}
	if !c.isOctagonRepresentableType(expectedType) {
		return ExprType{}, fmt.Errorf("function 'LoadOctagon' type argument expects .octagon-representable type, got %s", expectedType)
	}

	pathType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if pathType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if pathType.ValueType != (Type{Base: BaseTypeString}) {
		return ExprType{}, fmt.Errorf("function 'LoadOctagon' argument 1 expects String, got %s", pathType.ValueType)
	}
	if pathLiteral, ok := arguments[0].(ast.StringLiteralExpr); ok && !strings.HasSuffix(pathLiteral.Value, ".octagon") {
		return ExprType{}, fmt.Errorf("LoadOctagon path must end with .octagon")
	}

	return ExprType{ValueType: expectedType, Fallible: true}, nil
}

func (c checker) checkWriteOctagonBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if len(arguments) != 2 {
		return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
	}

	pathType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if pathType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if pathType.ValueType != (Type{Base: BaseTypeString}) {
		return ExprType{}, fmt.Errorf("function 'WriteOctagon' argument 1 expects String, got %s", pathType.ValueType)
	}
	if pathLiteral, ok := arguments[0].(ast.StringLiteralExpr); ok && !strings.HasSuffix(pathLiteral.Value, ".octagon") {
		return ExprType{}, fmt.Errorf("WriteOctagon path must end with .octagon")
	}

	valueType, err := c.checkExpr(scope, arguments[1], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if valueType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !c.isOctagonRepresentableType(valueType.ValueType) {
		return ExprType{}, fmt.Errorf("function 'WriteOctagon' argument 2 expects .octagon-representable value, got %s", valueType.ValueType)
	}
	return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
}

func (c checker) checkArtifactBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if callee == "ArtifactDocumentMarkdown" || callee == "ArtifactDocumentDocx" || callee == "ArtifactDocumentLatex" || callee == "ArtifactDocumentPdf" {
		displayName := "Artifact.Markdown"
		extension := ".md"
		if callee == "ArtifactDocumentDocx" {
			displayName = "Artifact.Docx"
			extension = ".docx"
		} else if callee == "ArtifactDocumentLatex" {
			displayName = "Artifact.Latex"
			extension = ".tex"
		} else if callee == "ArtifactDocumentPdf" {
			displayName = "Artifact.Pdf"
			extension = ".pdf"
		}
		if len(arguments) != 2 {
			return ExprType{}, fmt.Errorf("function '%s' expects (path: String, doc: Document.Doc); got %d arguments", displayName, len(arguments))
		}
		pathType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if pathType.Fallible || pathType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function '%s' argument 1 expects String, got %s", displayName, pathType.ValueType)
		}
		if path, ok := arguments[0].(ast.StringLiteralExpr); ok && !strings.HasSuffix(strings.ToLower(path.Value), extension) {
			return ExprType{}, fmt.Errorf("%s path must end with %s", displayName, extension)
		}
		docType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if docType.Fallible || docType.ValueType.Name != "Document.Doc" || docType.ValueType.IsArray {
			return ExprType{}, fmt.Errorf("function '%s' argument 2 expects Document.Doc, got %s", displayName, docType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeVoid}}, nil
	}
	if callee == "ArtifactCompileData" {
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function 'Artifact.WriteCompiledData' expects (path: String, symbol: String, value: typed data); got %d arguments", len(arguments))
		}
		for index := 0; index < 2; index++ {
			t, err := c.checkExpr(scope, arguments[index], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if t.Fallible || t.ValueType != (Type{Base: BaseTypeString}) {
				return ExprType{}, fmt.Errorf("function 'Artifact.WriteCompiledData' argument %d expects String, got %s", index+1, t.ValueType)
			}
		}
		if path, ok := arguments[0].(ast.StringLiteralExpr); ok && !strings.HasSuffix(path.Value, ".go") {
			return ExprType{}, fmt.Errorf("Artifact.WriteCompiledData path must end with .go")
		}
		valueType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if valueType.Fallible || !c.isOctagonRepresentableType(valueType.ValueType) {
			return ExprType{}, fmt.Errorf("function 'Artifact.WriteCompiledData' argument 3 expects typed immutable data, got %s", valueType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeInt}}, nil
	}
	delegate := ""
	switch callee {
	case "ArtifactWriteText":
		delegate = "FileWriteText"
	case "ArtifactWriteLines", "ArtifactWriteMarkdown":
		delegate = "FileWriteLines"
	case "ArtifactWriteCsv":
		delegate = "CsvWrite"
	case "ArtifactWriteOctagon":
		delegate = "WriteOctagon"
	case "ArtifactProgress":
		delegate = ""
	case "ArtifactCheckpoint":
		delegate = ""
	default:
		return ExprType{}, fmt.Errorf("runtime invariant violation: unknown artifact builtin '%s'", callee)
	}
	if callee == "ArtifactCheckpoint" {
		if len(arguments) != 1 {
			return ExprType{}, fmt.Errorf("function 'Artifact.Checkpoint' expects 1 arguments, got %d", len(arguments))
		}
		labelType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if labelType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if labelType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'Artifact.Checkpoint' argument 1 expects String, got %s", labelType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeVoid}}, nil
	}
	if callee == "ArtifactProgress" {
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function 'Artifact.Progress' expects (label: String, current: Int, total: Int); got %d arguments. Use Artifact.Checkpoint(label) for message-only progress", len(arguments))
		}
		labelType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if labelType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if labelType.ValueType != (Type{Base: BaseTypeString}) {
			return ExprType{}, fmt.Errorf("function 'Artifact.Progress' expects (label: String, current: Int, total: Int); argument 1 expects String, got %s. Use Artifact.Checkpoint(label) for message-only progress", labelType.ValueType)
		}
		currentType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if currentType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if currentType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'Artifact.Progress' expects (label: String, current: Int, total: Int); argument 2 expects Int, got %s. Use Artifact.Checkpoint(label) for message-only progress", currentType.ValueType)
		}
		totalType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if totalType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if totalType.ValueType != (Type{Base: BaseTypeInt}) {
			return ExprType{}, fmt.Errorf("function 'Artifact.Progress' expects (label: String, current: Int, total: Int); argument 3 expects Int, got %s. Use Artifact.Checkpoint(label) for message-only progress", totalType.ValueType)
		}
		return ExprType{ValueType: Type{Base: BaseTypeVoid}}, nil
	}
	_, err := c.checkBuiltinCallExpr(scope, delegate, nil, arguments, ctx)
	if err != nil {
		return ExprType{}, err
	}
	return ExprType{ValueType: Type{Base: BaseTypeVoid}}, nil
}

func (c checker) isOctagonRepresentableType(valueType Type) bool {
	visiting := map[string]bool{}
	var check func(Type) bool
	check = func(t Type) bool {
		if t.IsFunction || t.IsFlowInstance || t.Tuple != nil {
			return false
		}
		if refinement, ok := c.lookupRefinement(t.Name); ok {
			return check(refinement.base)
		}
		if t.IsArray {
			return check(peelArrayType(t))
		}
		if t.IsVector || t.IsMatrix {
			return check(Type{Base: t.Base, Dimension: t.Dimension})
		}
		if payload, option := c.optionPayload(t); option {
			return check(payload)
		}
		if t.Name != "" {
			if visiting[t.Name] {
				return true
			}
			visiting[t.Name] = true
			defer delete(visiting, t.Name)
			if record, ok := c.lookupRecord(t.Name); ok {
				for _, field := range record.fields {
					if !check(field) {
						return false
					}
				}
				return true
			}
			if enum, ok := c.lookupEnum(t.Name); ok {
				for _, variant := range enum.variants {
					if variant.payload != nil && !check(*variant.payload) {
						return false
					}
				}
				return true
			}
			return false
		}
		switch t.Base {
		case BaseTypeInt, BaseTypeFloat, BaseTypeBool, BaseTypeString, BaseTypeBytes:
			return true
		default:
			return false
		}
	}
	return check(valueType)
}

func (c checker) checkAppendBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if len(arguments) != 2 {
		return ExprType{}, fmt.Errorf("function '%s' expects 2 arguments, got %d", callee, len(arguments))
	}

	arrayType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if arrayType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !arrayType.ValueType.IsArray {
		return ExprType{}, fmt.Errorf("Append requires array as first argument")
	}

	expectedElementType := arrayType.ValueType
	expectedElementType = peelArrayType(expectedElementType)
	elementType, err := c.checkExprWithExpected(scope, arguments[1], ctx, c.optionExpected(&expectedElementType))
	if err != nil {
		return ExprType{}, err
	}
	if elementType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}

	if elementType.ValueType != expectedElementType && !(expectedElementType.Base == BaseTypeUI && isAssignable(elementType.ValueType, expectedElementType)) {
		if expectedElementType.Base == BaseTypeUI && elementType.ValueType.Base == BaseTypeUI {
			return ExprType{}, fmt.Errorf("Append element type must match array element type: expected %s, got %s%s", uiMessageLabel(expectedElementType.UIMessage), uiMessageLabel(elementType.ValueType.UIMessage), uiAnnotationHint(elementType.ValueType))
		}
		return ExprType{}, fmt.Errorf("Append element type must match array element type: expected %s, got %s", expectedElementType, elementType.ValueType)
	}

	return ExprType{ValueType: arrayType.ValueType}, nil
}

func (c checker) checkArrayCrossSectionBuiltinCallExpr(scope *scope, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if len(arguments) != 2 {
		return ExprType{}, fmt.Errorf("Array.CrossSection expects 2 arguments")
	}

	arrayType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if arrayType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if arrayType.ValueType.IsVector {
		return ExprType{}, fmt.Errorf("Array.CrossSection operates on arrays, not %s; use Vector-specific APIs", arrayType.ValueType)
	}
	if arrayType.ValueType.IsMatrix {
		return ExprType{}, fmt.Errorf("Array.CrossSection operates on arrays, not %s; use Matrix-specific APIs", arrayType.ValueType)
	}
	if !arrayType.ValueType.IsArray || arrayType.ValueType.ArrayDepth != 1 {
		return ExprType{}, fmt.Errorf("Array.CrossSection expects a 1D array as its first argument")
	}

	rangeType, err := c.checkExpr(scope, arguments[1], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if rangeType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if rangeType.ValueType != (Type{Base: BaseTypeRange}) {
		return ExprType{}, fmt.Errorf("Array.CrossSection expects a Range as its second argument")
	}

	return ExprType{ValueType: arrayType.ValueType}, nil
}

func (c checker) checkArrayWhereBuiltinCallExpr(scope *scope, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	if len(arguments) != 2 {
		return ExprType{}, fmt.Errorf("Array.Where expects 2 arguments")
	}

	arrayType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if arrayType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !arrayType.ValueType.IsArray && arrayType.ValueType.IsVector {
		return ExprType{}, fmt.Errorf("Array.Where operates on arrays, not %s; use Vector-specific APIs", arrayType.ValueType)
	}
	if !arrayType.ValueType.IsArray && arrayType.ValueType.IsMatrix {
		return ExprType{}, fmt.Errorf("Array.Where operates on arrays, not %s; use Matrix-specific APIs", arrayType.ValueType)
	}
	if !arrayType.ValueType.IsArray || arrayType.ValueType.ArrayDepth != 1 {
		return ExprType{}, fmt.Errorf("Array.Where expects a 1D array as its first argument")
	}

	maskType, err := c.checkExpr(scope, arguments[1], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if maskType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if maskType.ValueType != (Type{Base: BaseTypeBool, IsArray: true, ArrayDepth: 1}) {
		return ExprType{}, fmt.Errorf("Array.Where expects a Bool[] mask as its second argument")
	}

	return ExprType{ValueType: arrayType.ValueType}, nil
}

func isPrintableType(valueType Type) bool {
	if valueType.Name != "" {
		return !valueType.IsArray && !valueType.IsVector && !valueType.IsMatrix
	}
	if valueType.IsArray {
		return valueType.Base == BaseTypeInt || valueType.Base == BaseTypeFloat || valueType.Base == BaseTypeComplex || valueType.Base == BaseTypeBool || valueType.Base == BaseTypeString
	}
	if valueType.IsVector || valueType.IsMatrix {
		return valueType.Base == BaseTypeInt || valueType.Base == BaseTypeFloat || valueType.Base == BaseTypeComplex
	}
	return valueType.Base == BaseTypeInt || valueType.Base == BaseTypeFloat || valueType.Base == BaseTypeComplex || valueType.Base == BaseTypeBool || valueType.Base == BaseTypeString || valueType.Base == BaseTypeBytes || valueType.Base == BaseTypeError
}

func (c checker) checkPlotBuiltinCallExpr(scope *scope, callee string, arguments []ast.Expr, ctx functionContext) (ExprType, error) {
	intType := Type{Base: BaseTypeInt}
	stringType := Type{Base: BaseTypeString}
	pixelIntType := Type{Base: BaseTypeInt, Dimension: uiPixelDimension}
	if callee == "PlotLine" || callee == "PlotScatter" {
		if len(arguments) != 3 {
			return ExprType{}, fmt.Errorf("function '%s' expects 3 arguments, got %d", callee, len(arguments))
		}
		xType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if xType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if err := requirePlotArrayType(callee, 1, xType.ValueType); err != nil {
			return ExprType{}, err
		}
		yType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if yType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if err := requirePlotArrayType(callee, 2, yType.ValueType); err != nil {
			return ExprType{}, err
		}
		pathType, err := c.checkExpr(scope, arguments[2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if pathType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if pathType.ValueType != stringType {
			return ExprType{}, fmt.Errorf("function '%s' argument 3 expects String, got %s", callee, pathType.ValueType)
		}
		return ExprType{ValueType: intType}, nil
	}
	if callee == "PlotRenderLine" || callee == "PlotRenderScatter" {
		if len(arguments) != 9 {
			return ExprType{}, fmt.Errorf("function '%s' expects 9 arguments, got %d", callee, len(arguments))
		}
		xType, err := c.checkExpr(scope, arguments[0], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if xType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if err := requirePlotArrayType(callee, 1, xType.ValueType); err != nil {
			return ExprType{}, err
		}
		yType, err := c.checkExpr(scope, arguments[1], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if yType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if err := requirePlotArrayType(callee, 2, yType.ValueType); err != nil {
			return ExprType{}, err
		}
		for idx, expected := range []Type{stringType, pixelIntType, pixelIntType, stringType, stringType, stringType, stringType} {
			current, err := c.checkExpr(scope, arguments[idx+2], ctx)
			if err != nil {
				return ExprType{}, err
			}
			if current.Fallible {
				return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if current.ValueType != expected {
				return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+3, expected, current.ValueType)
			}
		}
		return ExprType{ValueType: intType, Fallible: true}, nil
	}
	if len(arguments) != 9 {
		return ExprType{}, fmt.Errorf("function '%s' expects 9 arguments, got %d", callee, len(arguments))
	}
	valuesType, err := c.checkExpr(scope, arguments[0], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if valuesType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if err := requirePlotArrayType(callee, 1, valuesType.ValueType); err != nil {
		return ExprType{}, err
	}
	binsType, err := c.checkExpr(scope, arguments[1], ctx)
	if err != nil {
		return ExprType{}, err
	}
	if binsType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if binsType.ValueType != intType {
		return ExprType{}, fmt.Errorf("function '%s' argument 2 expects Int, got %s", callee, binsType.ValueType)
	}
	for idx, expected := range []Type{stringType, pixelIntType, pixelIntType, stringType, stringType, stringType, stringType} {
		current, err := c.checkExpr(scope, arguments[idx+2], ctx)
		if err != nil {
			return ExprType{}, err
		}
		if current.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if current.ValueType != expected {
			return ExprType{}, fmt.Errorf("function '%s' argument %d expects %s, got %s", callee, idx+3, expected, current.ValueType)
		}
	}
	return ExprType{ValueType: intType, Fallible: true}, nil
}

func requirePlotArrayType(functionName string, index int, valueType Type) error {
	if !valueType.IsArray {
		return fmt.Errorf("function '%s' argument %d expects Int[] or Float[], got %s", functionName, index, valueType)
	}
	if !valueType.Dimension.IsDimensionless() {
		return fmt.Errorf("function '%s' does not accept dimensioned arrays", functionName)
	}
	switch valueType.Base {
	case BaseTypeInt, BaseTypeFloat:
		return nil
	default:
		return fmt.Errorf("function '%s' argument %d expects Int[] or Float[], got %s", functionName, index, valueType)
	}
}

func (c checker) checkArrayLiteralExpr(scope *scope, expr ast.ArrayLiteralExpr, ctx functionContext, expected *Type) (Type, error) {
	return c.checkArrayLiteral(scope, expr, ctx, expected, false)
}

// fillNeedsExtent is the diagnostic for `value ...` where nothing fixes the
// length of the array.
const fillNeedsExtent = "`value ...` fills the rest of an array whose length is already fixed: a column of a record table, or a row assigned with `rows[i] = [...]`. Nothing fixes the length here; write a count, as in `[value ... n]`"

// checkLiteralElement types one element of an array, vector or matrix-row
// literal. For a repeated element it checks the count and answers with the
// type of the value that is repeated, and with that value's expression.
func (c checker) checkLiteralElement(scope *scope, element ast.Expr, ctx functionContext, expected *Type) (ExprType, ast.Expr, error) {
	repeat, repeated := element.(ast.RepeatExpr)
	if !repeated {
		elementType, err := c.checkExprWithExpected(scope, element, ctx, expected)
		return elementType, element, err
	}
	if repeat.Count != nil {
		if err := c.checkRepeatCount(scope, repeat.Count, ctx); err != nil {
			return ExprType{}, nil, err
		}
	}
	elementType, err := c.checkExprWithExpected(scope, repeat.Value, ctx, expected)
	return elementType, repeat.Value, err
}

// checkRepeatCount checks the count of `value ... count` or of a repeated
// matrix row. It is a plain Int; zero is a count like any other.
func (c checker) checkRepeatCount(scope *scope, count ast.Expr, ctx functionContext) error {
	countType, err := c.checkExpr(scope, count, ctx)
	if err != nil {
		return fmt.Errorf("repeat count: %w", err)
	}
	if countType.Fallible {
		return fmt.Errorf("repeat count is fallible and must be handled explicitly")
	}
	if !isAssignable(countType.ValueType, Type{Base: BaseTypeInt}) {
		return fmt.Errorf("repeat count must be Int, got %s", countType.ValueType)
	}
	if value, known := staticIntegerValue(count); known && value < 0 {
		return fmt.Errorf("repeat count must not be negative, got %d", value)
	}
	return nil
}

// staticLiteralLength is the number of elements a list of literal elements
// produces, when every count in it is a constant. fill reports a trailing
// `value ...`, which the length does not include.
func staticLiteralLength(elements []ast.Expr) (length int64, known bool, fill bool) {
	known = true
	for _, element := range elements {
		repeat, repeated := element.(ast.RepeatExpr)
		switch {
		case !repeated:
			length++
		case repeat.IsFill():
			fill = true
		default:
			count, constant := staticIntegerValue(repeat.Count)
			if !constant {
				known = false
				continue
			}
			length += count
		}
	}
	return length, known, fill
}

// checkArrayLiteral types an array literal. allowFill is set by the three
// constructs that fix an array's length and so can complete a `value ...`.
func (c checker) checkArrayLiteral(scope *scope, expr ast.ArrayLiteralExpr, ctx functionContext, expected *Type, allowFill bool) (Type, error) {
	if len(expr.Elements) == 0 {
		if expected == nil {
			return Type{}, fmt.Errorf("empty array literal `[]` requires an expected array type; write `var values: Int[] = []` or assign it where an array type is already known")
		}
		if !expected.IsArray {
			return Type{}, fmt.Errorf("empty array literal `[]` requires array type context, got %s; use an explicit annotation like `var values: Int[] = []`", *expected)
		}
		if expected.Base == BaseTypeUI && expected.UIMessage == uiMessageAny {
			// No children, so no message.
			return withUIMessage(*expected, uiMessageNone), nil
		}
		return *expected, nil
	}
	if !allowFill {
		if _, fill := ast.EndsInFill(expr); fill {
			return Type{}, fmt.Errorf("%s", fillNeedsExtent)
		}
	}
	if expected != nil && expected.IsArray {
		elementExpected := peelArrayType(*expected)
		// An array in a place that takes UI of any message has the
		// message its elements join to.
		joinMessages := elementExpected.Base == BaseTypeUI && elementExpected.UIMessage == uiMessageAny
		joined := uiMessageNone
		for index, element := range expr.Elements {
			elementType, value, err := c.checkLiteralElement(scope, element, ctx, &elementExpected)
			if err != nil {
				return Type{}, fmt.Errorf("array element %d: %w", index, err)
			}
			if elementType.Fallible {
				return Type{}, fmt.Errorf("array element %d is fallible and must be handled explicitly", index)
			}
			if !isAssignable(elementType.ValueType, elementExpected) {
				if !c.isRefinedExpected(elementExpected) {
					return Type{}, fmt.Errorf("array element %d expects %s, got %s", index, elementExpected, elementType.ValueType)
				}
				if err := c.admitRefined(scope, value, elementType.ValueType, elementExpected); err != nil {
					return Type{}, fmt.Errorf("invalid refined array element %d: %w", index, err)
				}
			}
			if joinMessages {
				next, err := joinUIMessage(joined, elementType.ValueType.UIMessage)
				if err != nil {
					return Type{}, fmt.Errorf("array element %d: %w", index, err)
				}
				joined = next
			}
		}
		if joinMessages {
			return withUIMessage(*expected, joined), nil
		}
		return *expected, nil
	}

	firstType, _, err := c.checkLiteralElement(scope, expr.Elements[0], ctx, nil)
	if err != nil {
		return Type{}, err
	}
	if firstType.Fallible {
		return Type{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	for _, element := range expr.Elements[1:] {
		elementType, _, err := c.checkLiteralElement(scope, element, ctx, nil)
		if err != nil {
			return Type{}, err
		}
		if elementType.Fallible {
			return Type{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if elementType.ValueType != firstType.ValueType {
			if firstType.ValueType.Base == BaseTypeUI && isAssignable(withUIMessage(elementType.ValueType, uiMessageNone), withUIMessage(firstType.ValueType, uiMessageNone)) {
				joined, err := joinUIMessage(firstType.ValueType.UIMessage, elementType.ValueType.UIMessage)
				if err != nil {
					return Type{}, fmt.Errorf("array literal: %w", err)
				}
				firstType.ValueType.UIMessage = joined
				continue
			}
			return Type{}, fmt.Errorf("array literal elements must all have the same type; found %s and %s. Use a record to group values of different types", firstType.ValueType, elementType.ValueType)
		}
	}

	return withArrayDepth(Type{Name: firstType.ValueType.Name, Base: firstType.ValueType.Base, Dimension: firstType.ValueType.Dimension, IsVector: firstType.ValueType.IsVector, IsMatrix: firstType.ValueType.IsMatrix, UIMessage: firstType.ValueType.UIMessage}, firstType.ValueType.ArrayDepth+1), nil
}

func (c checker) checkVectorLiteralExpr(scope *scope, expr ast.VectorLiteralExpr, ctx functionContext) (Type, error) {
	if len(expr.Elements) == 0 {
		return Type{}, fmt.Errorf("empty vector literals are not supported")
	}
	firstType, _, err := c.checkLiteralElement(scope, expr.Elements[0], ctx, nil)
	if err != nil {
		return Type{}, err
	}
	if firstType.Fallible {
		return Type{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !isNumericScalar(firstType.ValueType) {
		return Type{}, fmt.Errorf("Vector literals require numeric elements, got %s", firstType.ValueType)
	}
	for _, element := range expr.Elements[1:] {
		elementType, _, err := c.checkLiteralElement(scope, element, ctx, nil)
		if err != nil {
			return Type{}, err
		}
		if elementType.Fallible {
			return Type{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if elementType.ValueType != firstType.ValueType {
			return Type{}, fmt.Errorf("Vector literals require homogeneous element type")
		}
	}
	return Type{Base: firstType.ValueType.Base, Dimension: firstType.ValueType.Dimension, IsVector: true}, nil
}

func (c checker) checkMatrixLiteralExpr(scope *scope, expr ast.MatrixLiteralExpr, ctx functionContext) (Type, error) {
	if len(expr.Rows) == 0 {
		return Type{}, fmt.Errorf("empty matrix literals are not supported")
	}
	if len(expr.Rows[0]) == 0 {
		return Type{}, fmt.Errorf("matrix rows must not be empty")
	}
	firstType, _, err := c.checkLiteralElement(scope, expr.Rows[0][0], ctx, nil)
	if err != nil {
		return Type{}, err
	}
	if firstType.Fallible {
		return Type{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if !isNumericScalar(firstType.ValueType) {
		return Type{}, fmt.Errorf("Matrix literals require numeric elements, got %s", firstType.ValueType)
	}
	// Rows whose length is a constant are compared here. A row with a
	// computed count is compared with the others when the literal is
	// evaluated.
	expectedCols, colsKnown := int64(0), false
	for index, row := range expr.Rows {
		if cols, known, _ := staticLiteralLength(row); known {
			if colsKnown && cols != expectedCols {
				return Type{}, fmt.Errorf("matrix rows must all have equal length")
			}
			expectedCols, colsKnown = cols, true
		}
		if count := expr.RowCount(index); count != nil {
			if err := c.checkRepeatCount(scope, count, ctx); err != nil {
				// After the count of a row, `[` starts the next row, so
				// `... counts[i]` is the count `counts` and the row `[i]`.
				if countType, typeErr := c.checkExpr(scope, count, ctx); typeErr == nil && (countType.ValueType.IsArray || countType.ValueType.IsVector || countType.ValueType.IsMatrix) {
					return Type{}, fmt.Errorf("%w; a `[` after the count of a matrix row starts the next row, so a count that indexes something is written in parentheses, as in `[0.0, 0.0] ... (counts[i])`", err)
				}
				return Type{}, err
			}
		}
		for _, element := range row {
			elementType, _, err := c.checkLiteralElement(scope, element, ctx, nil)
			if err != nil {
				return Type{}, err
			}
			if elementType.Fallible {
				return Type{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
			}
			if elementType.ValueType != firstType.ValueType {
				return Type{}, fmt.Errorf("Matrix literals require homogeneous element type")
			}
		}
	}
	return Type{Base: firstType.ValueType.Base, Dimension: firstType.ValueType.Dimension, IsMatrix: true}, nil
}

func (c checker) checkRecordLiteralExpr(scope *scope, expr ast.RecordLiteralExpr, ctx functionContext) (ExprType, error) {
	recordDecl, ok := c.lookupRecord(expr.TypeName)
	if !ok {
		if c.isKnownTypeName(expr.TypeName) {
			return ExprType{}, fmt.Errorf("record literal requires record type, got %s", expr.TypeName)
		}
		return ExprType{}, fmt.Errorf("unknown record type: %s", expr.TypeName)
	}
	seen := make(map[string]struct{}, len(expr.Fields))
	for _, field := range expr.Fields {
		if _, exists := seen[field.Name]; exists {
			if recordDecl.isTable {
				return ExprType{}, fmt.Errorf("[OCT-RTBL007] record '%s' field '%s' specified more than once", expr.TypeName, field.Name)
			}
			return ExprType{}, fmt.Errorf("record '%s' field '%s' specified more than once", expr.TypeName, field.Name)
		}
		seen[field.Name] = struct{}{}

		expectedType, exists := recordDecl.fields[field.Name]
		if !exists {
			if recordDecl.isTable {
				return ExprType{}, fmt.Errorf("[OCT-RTBL009] record '%s' has no field '%s'", expr.TypeName, field.Name)
			}
			return ExprType{}, fmt.Errorf("record '%s' has no field '%s'", expr.TypeName, field.Name)
		}
		actualType, err := c.checkColumnOrField(scope, field.Value, ctx, expectedType, recordDecl.isTable)
		if err != nil {
			if recordDecl.isTable {
				return ExprType{}, fmt.Errorf("[OCT-RTBL010] record table '%s' column '%s': %w", expr.TypeName, field.Name, err)
			}
			return ExprType{}, err
		}
		if actualType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isAssignable(actualType.ValueType, expectedType) {
			if !c.isRefinedExpected(expectedType) {
				if recordDecl.isTable {
					return ExprType{}, fmt.Errorf("[OCT-RTBL010] record '%s' field '%s' expects %s, got %s", expr.TypeName, field.Name, expectedType, actualType.ValueType)
				}
				return ExprType{}, fmt.Errorf("record '%s' field '%s' expects %s, got %s", expr.TypeName, field.Name, expectedType, actualType.ValueType)
			}
			err := c.admitRefined(scope, field.Value, actualType.ValueType, expectedType)
			if err != nil {
				if recordDecl.isTable {
					return ExprType{}, fmt.Errorf("[OCT-RTBL010] record '%s' field '%s': %w", expr.TypeName, field.Name, err)
				}
				return ExprType{}, fmt.Errorf("record '%s' invalid refined field '%s': %w", expr.TypeName, field.Name, err)
			}
		}
	}
	for _, fieldName := range recordDecl.fieldOrder {
		if _, exists := seen[fieldName]; !exists {
			if recordDecl.isTable {
				return ExprType{}, fmt.Errorf("[OCT-RTBL008] record '%s' missing field '%s'", expr.TypeName, fieldName)
			}
			return ExprType{}, fmt.Errorf("record '%s' missing field '%s'", expr.TypeName, fieldName)
		}
	}
	if recordDecl.isTable {
		// A column that ends in `value ...` takes the row count from the
		// columns that do not, so at least one column has to give it.
		lengths := make(map[string]int64, len(expr.Fields))
		filled := make(map[string]int64)
		allKnown := true
		for _, field := range expr.Fields {
			literal, ok := field.Value.(ast.ArrayLiteralExpr)
			if !ok {
				allKnown = false
				continue
			}
			length, known, fill := staticLiteralLength(literal.Elements)
			switch {
			case fill && known:
				filled[field.Name] = length
			case fill:
				filled[field.Name] = -1
			case known:
				lengths[field.Name] = length
			default:
				allKnown = false
			}
		}
		if len(filled) == len(expr.Fields) && len(filled) > 0 {
			return ExprType{}, fmt.Errorf("[OCT-RTBL011] record table '%s': every column ends in `...`, so no column gives the row count; write one column out, or give it a count as in `[value ... n]`", expr.TypeName)
		}
		for _, name := range recordDecl.fieldOrder {
			before, isFilled := filled[name]
			if !isFilled || before < 0 {
				continue
			}
			for _, other := range recordDecl.fieldOrder {
				if rows, given := lengths[other]; given && before > rows {
					return ExprType{}, fmt.Errorf("[OCT-RTBL002] record table '%s' column '%s' has %d elements before `...` and column '%s' gives the table %d rows", expr.TypeName, name, before, other, rows)
				}
			}
		}
		// The columns that state a constant length must agree on it. This is
		// decided here only when every column that is not filled states one;
		// otherwise construction compares the lengths.
		if allKnown && len(lengths) > 1 {
			want, mismatch := lengths[expr.Fields[0].Name], false
			for _, name := range recordDecl.fieldOrder {
				if length, stated := lengths[name]; stated {
					want = length
					break
				}
			}
			for _, length := range lengths {
				mismatch = mismatch || length != want
			}
			if mismatch {
				parts := make([]string, 0, len(recordDecl.fieldOrder))
				for _, name := range recordDecl.fieldOrder {
					if length, stated := lengths[name]; stated {
						parts = append(parts, fmt.Sprintf("%s: %d", name, length))
					}
				}
				return ExprType{}, fmt.Errorf("[OCT-RTBL002] record table '%s' columns have inconsistent literal lengths: %s", expr.TypeName, strings.Join(parts, ", "))
			}
		}
	}
	return ExprType{ValueType: Type{Name: expr.TypeName}}, nil
}

// checkColumnOrField types the value given for a record field. A column of a
// record table has the table's row count for its length, so an array literal
// there may end in `value ...`.
func (c checker) checkColumnOrField(scope *scope, value ast.Expr, ctx functionContext, expected Type, isTableColumn bool) (ExprType, error) {
	if literal, fill := ast.EndsInFill(value); fill && isTableColumn {
		valueType, err := c.checkArrayLiteral(scope, literal, ctx, &expected, true)
		return ExprType{ValueType: valueType}, err
	}
	return c.checkExprWithExpected(scope, value, ctx, &expected)
}

func (c checker) checkRecordUpdateExpr(scope *scope, expr ast.RecordUpdateExpr, ctx functionContext) (ExprType, error) {
	sourceType, err := c.checkExpr(scope, expr.Source, ctx)
	if err != nil {
		return ExprType{}, err
	}
	if sourceType.Fallible {
		return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
	}
	if sourceType.ValueType.Base != "" || sourceType.ValueType.Name == "" || sourceType.ValueType.IsArray {
		return ExprType{}, fmt.Errorf("record update source must be a record value, got %s", sourceType.ValueType)
	}
	recordDecl, ok := c.lookupRecord(sourceType.ValueType.Name)
	if !ok {
		return ExprType{}, fmt.Errorf("unknown record type: %s", sourceType.ValueType.Name)
	}
	for _, field := range expr.Fields {
		fieldType, exists := recordDecl.fields[field.Name]
		if !exists {
			return ExprType{}, fmt.Errorf("type '%s' has no field '%s'", sourceType.ValueType.Name, field.Name)
		}
		valueType, err := c.checkColumnOrField(scope, field.Value, ctx, fieldType, recordDecl.isTable)
		if err != nil {
			if recordDecl.isTable {
				return ExprType{}, fmt.Errorf("[OCT-RTBL004] record table '%s' column '%s': %w", sourceType.ValueType.Name, field.Name, err)
			}
			return ExprType{}, err
		}
		if valueType.Fallible {
			return ExprType{}, fmt.Errorf("fallible expression must be handled explicitly; use '?' to propagate, '!' to assert success, or match to handle the Error")
		}
		if !isAssignable(valueType.ValueType, fieldType) {
			if !c.isRefinedExpected(fieldType) {
				if recordDecl.isTable {
					return ExprType{}, fmt.Errorf("[OCT-RTBL004] record table '%s' column '%s' expects %s, got %s", sourceType.ValueType.Name, field.Name, fieldType, valueType.ValueType)
				}
				return ExprType{}, fmt.Errorf("field '%s' on type '%s' expects %s, got %s", field.Name, sourceType.ValueType.Name, fieldType, valueType.ValueType)
			}
			if err := c.admitRefined(scope, field.Value, valueType.ValueType, fieldType); err != nil {
				return ExprType{}, fmt.Errorf("field '%s' on type '%s': %w", field.Name, sourceType.ValueType.Name, err)
			}
		}
	}
	return sourceType, nil
}

func (c checker) resolveReturnType(typeRef ast.TypeRef) (Type, error) {
	return c.resolveType(typeRef, true)
}

func (c checker) resolveNonReturnType(typeRef ast.TypeRef) (Type, error) {
	return c.resolveType(typeRef, false)
}

func (c checker) resolveType(typeRef ast.TypeRef, allowVoid bool) (Type, error) {
	if typeRef.FlowInstanceOf != nil {
		result, err := c.resolveType(*typeRef.FlowInstanceOf, false)
		if err != nil {
			return Type{}, err
		}
		copy := result
		return Type{IsFlowInstance: true, FlowIdentity: typeRef.FlowIdentity, FlowResultType: result.String(), FlowResult: &copy}, nil
	}
	if typeRef.Package == "" && typeRef.Name == ast.OptionTypeName {
		if len(typeRef.TypeArguments) == 0 {
			return Type{}, fmt.Errorf("Option needs its type argument: write Option<T>, as in Option<Float>")
		}
		return c.resolveOptionType(typeRef)
	}
	if typeRef.Package == "" && typeRef.Name == string(BaseTypeUI) && len(typeRef.TypeArguments) > 0 {
		return c.resolveUIType(typeRef)
	}
	if len(typeRef.TypeArguments) > 0 {
		return Type{}, fmt.Errorf("unelaborated parametric type %s reached ordinary type checking", typeRef.Name)
	}
	if len(typeRef.TupleOf) > 0 {
		if typeRef.IsArray || typeRef.ArrayDepth > 0 || typeRef.VectorOf != nil || typeRef.MatrixOf != nil || typeRef.Function != nil || typeRef.Name != "" || typeRef.Package != "" || typeRef.HasUnit {
			return Type{}, fmt.Errorf("tuple types are not part of Oct's public language. Use a record with named fields instead")
		}
		if len(typeRef.TupleOf) < 2 {
			return Type{}, fmt.Errorf("tuple types are not part of Oct's public language. Use a record with named fields instead")
		}
		elements := make([]Type, 0, len(typeRef.TupleOf))
		for _, elementRef := range typeRef.TupleOf {
			if len(elementRef.TupleOf) > 0 {
				return Type{}, fmt.Errorf("tuple types are not part of Oct's public language. Use a record with named fields instead")
			}
			elementType, err := c.resolveType(elementRef, false)
			if err != nil {
				return Type{}, err
			}
			elements = append(elements, elementType)
		}
		return Type{Tuple: &tupleType{Elements: elements}}, nil
	}

	arrayDepth := typeRef.ArrayDepth
	if typeRef.IsArray && arrayDepth == 0 {
		arrayDepth = 1
	}

	if typeRef.Function != nil {
		functionRef := typeRef.Function
		parameters := make([]Type, 0, len(functionRef.Parameters))
		for _, parameterRef := range functionRef.Parameters {
			parameterType, err := c.resolveType(parameterRef, false)
			if err != nil {
				return Type{}, err
			}
			parameters = append(parameters, parameterType)
		}
		returnType, err := c.resolveType(functionRef.ReturnType, false)
		if err != nil {
			return Type{}, err
		}
		signature := functionSignature{parameters: parameters, returnType: returnType, isFallible: functionRef.IsFallible}
		if functionRef.IsFallible {
			if functionRef.ErrorType == nil {
				return Type{}, fmt.Errorf("fallible function type must specify Error")
			}
			errorType, err := c.resolveType(*functionRef.ErrorType, false)
			if err != nil {
				return Type{}, err
			}
			if errorType != (Type{Base: BaseTypeError}) {
				return Type{}, fmt.Errorf("fallible function type must use Error")
			}
		}
		key := signature.String()
		c.functionTypes[key] = signature
		return Type{IsFunction: true, FunctionSignature: key}, nil
	}

	if typeRef.VectorOf != nil || typeRef.MatrixOf != nil {
		var elementRef ast.TypeRef
		isVector := typeRef.VectorOf != nil
		if isVector {
			elementRef = *typeRef.VectorOf
		} else {
			elementRef = *typeRef.MatrixOf
		}
		elementType, err := c.resolveType(elementRef, false)
		if err != nil {
			return Type{}, err
		}
		if !isNumericScalar(elementType) {
			if isVector {
				return Type{}, fmt.Errorf("Vector does not support %s elements in M16", elementType)
			}
			return Type{}, fmt.Errorf("Matrix does not support %s elements in M16", elementType)
		}
		return withArrayDepth(Type{Base: elementType.Base, Dimension: elementType.Dimension, IsVector: isVector, IsMatrix: !isVector}, arrayDepth), nil
	}

	qualifiedName := typeRef.Name
	if typeRef.Package != "" {
		qualifiedName = typeRef.Package + "." + typeRef.Name
		imported, ok := c.importedPackages[typeRef.Package]
		if !ok {
			if c.allowUnresolvedImportedTypes {
				if typeRef.HasUnit {
					return Type{}, fmt.Errorf("invalid dimension-qualified type syntax: %s<%s>", qualifiedName, typeRef.Dimension.String())
				}
				return withArrayDepth(Type{Name: qualifiedName}, arrayDepth), nil
			}
			return Type{}, fmt.Errorf("unknown package '%s'", typeRef.Package)
		}
		if _, ok := imported.records[typeRef.Name]; ok {
			if typeRef.HasUnit {
				return Type{}, fmt.Errorf("invalid dimension-qualified type syntax: %s<%s>", qualifiedName, typeRef.Dimension.String())
			}
			return withArrayDepth(Type{Name: qualifiedName}, arrayDepth), nil
		}
		if _, ok := imported.enums[typeRef.Name]; ok {
			if typeRef.HasUnit {
				return Type{}, fmt.Errorf("invalid dimension-qualified type syntax: %s<%s>", qualifiedName, typeRef.Dimension.String())
			}
			return withArrayDepth(Type{Name: qualifiedName}, arrayDepth), nil
		}
		if refinement, ok := imported.refinements[typeRef.Name]; ok {
			if typeRef.HasUnit {
				return Type{}, fmt.Errorf("refined concept '%s' cannot be dimension-qualified at its use site", qualifiedName)
			}
			base := refinement.base
			base.Name = qualifiedName
			return withArrayDepth(base, base.ArrayDepth+arrayDepth), nil
		}
		if _, ok := imported.functions[typeRef.Name]; ok {
			return Type{}, fmt.Errorf("package-qualified function '%s.%s' used where a type is required", typeRef.Package, typeRef.Name)
		}
		if _, ok := imported.wrapperFunctions[typeRef.Name]; ok {
			return Type{}, fmt.Errorf("package-qualified function '%s.%s' used where a type is required", typeRef.Package, typeRef.Name)
		}
		return Type{}, fmt.Errorf("package '%s' has no type '%s'", typeRef.Package, typeRef.Name)
	}
	if refinement, ok := c.refinements[typeRef.Name]; ok {
		if typeRef.HasUnit {
			return Type{}, fmt.Errorf("refined concept '%s' cannot be dimension-qualified at its use site", typeRef.Name)
		}
		base := refinement.base
		base.Name = typeRef.Name
		base = withArrayDepth(base, base.ArrayDepth+arrayDepth)
		return base, nil
	}

	baseType, err := resolveBaseType(typeRef.Name)
	if err != nil {
		if _, isRecord := c.records[typeRef.Name]; !isRecord {
			if _, isEnum := c.enums[typeRef.Name]; !isEnum {
				if _, isDeclaredType := c.typeNames[typeRef.Name]; !isDeclaredType {
					return Type{}, err
				}
			}
		}
		if typeRef.HasUnit {
			return Type{}, fmt.Errorf("invalid dimension-qualified type syntax: %s<%s>", typeRef.Name, typeRef.Dimension.String())
		}
		return withArrayDepth(Type{Name: typeRef.Name}, arrayDepth), nil
	}
	if typeRef.HasUnit && !isDimensionCapableBaseType(baseType) {
		return Type{}, fmt.Errorf("invalid dimension-qualified type syntax: %s<%s>", typeRef.Name, typeRef.Dimension.String())
	}
	if arrayDepth > 0 {
		if baseType == BaseTypeError || baseType == BaseTypeRange || baseType == BaseTypeVoid {
			return Type{}, fmt.Errorf("unknown type: %s%s", typeRef.Name, strings.Repeat("[]", arrayDepth))
		}
		if baseType == BaseTypeUI {
			return uiOf(uiMessagePoly, arrayDepth), nil
		}
		return withArrayDepth(Type{Base: baseType, Dimension: typeRef.Dimension}, arrayDepth), nil
	}
	if baseType == BaseTypeVoid && !allowVoid {
		return Type{}, fmt.Errorf("Void is only allowed as a function return type")
	}
	if baseType == BaseTypeUI {
		return uiOf(uiMessagePoly, 0), nil
	}
	return Type{Base: baseType, Dimension: typeRef.Dimension}, nil
}

func resolveBaseType(name string) (BaseType, error) {
	switch BaseType(name) {
	case BaseTypeInt, BaseTypeFloat, BaseTypeComplex, BaseTypeBool, BaseTypeString, BaseTypeBytes, BaseTypeError, BaseTypeVoid, BaseTypeRange, BaseTypeUI:
		return BaseType(name), nil
	default:
		return "", fmt.Errorf("unknown type: %s", name)
	}
}

func (c checker) checkBinaryExpr(operator string, leftType Type, rightType Type) (Type, error) {
	// Ordinary computation consumes the representation and conservatively loses
	// refinement identity. Direct bindings, storage, indexing and calls preserve
	// identity because they do not compute a new value.
	if leftType.Name != "" && leftType.Base != "" {
		leftType.Name = ""
	}
	if rightType.Name != "" && rightType.Base != "" {
		rightType.Name = ""
	}
	if operator == "and" || operator == "or" {
		if leftType != (Type{Base: BaseTypeBool}) || rightType != (Type{Base: BaseTypeBool}) {
			return Type{}, fmt.Errorf("operator '%s' requires Bool operands", operator)
		}
		return Type{Base: BaseTypeBool}, nil
	}
	if isComparisonOperator(operator) {
		return c.checkComparisonExpr(operator, leftType, rightType)
	}
	if leftType.IsVector || leftType.IsMatrix || rightType.IsVector || rightType.IsMatrix {
		return c.checkLinearAlgebraBinaryExpr(operator, leftType, rightType)
	}
	if operator == "+" && leftType == (Type{Base: BaseTypeString}) && rightType == (Type{Base: BaseTypeString}) {
		return Type{Base: BaseTypeString}, nil
	}
	if leftType.Base == BaseTypeRange || rightType.Base == BaseTypeRange || leftType.Base == BaseTypeString || rightType.Base == BaseTypeString || leftType.Base == BaseTypeBytes || rightType.Base == BaseTypeBytes || leftType.Base == BaseTypeError || rightType.Base == BaseTypeError {
		return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
	}
	if leftType.IsArray || rightType.IsArray {
		return c.checkArrayBinaryExpr(operator, leftType, rightType)
	}
	if leftType.Base == BaseTypeBool || rightType.Base == BaseTypeBool || leftType.Name != "" || rightType.Name != "" {
		return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
	}
	if isComplexScalar(leftType) || isComplexScalar(rightType) {
		return checkComplexBinaryExpr(operator, leftType, rightType)
	}

	resultBase := BaseTypeInt
	if leftType.Base == BaseTypeFloat || rightType.Base == BaseTypeFloat {
		resultBase = BaseTypeFloat
	}

	switch operator {
	case "+", "-":
		if leftType.Dimension != rightType.Dimension {
			return Type{}, fmt.Errorf("cannot %s %s and %s", operatorName(operator), formatDimension(leftType.Dimension), formatDimension(rightType.Dimension))
		}
		return Type{Base: resultBase, Dimension: leftType.Dimension}, nil
	case "*":
		return Type{Base: resultBase, Dimension: leftType.Dimension.Multiply(rightType.Dimension)}, nil
	case "/":
		resultDimension := leftType.Dimension.Divide(rightType.Dimension)
		if resultBase == BaseTypeInt && !resultDimension.IsDimensionless() {
			resultBase = BaseTypeFloat
		}
		return Type{Base: resultBase, Dimension: resultDimension}, nil
	case "%":
		if leftType.Base != BaseTypeInt || rightType.Base != BaseTypeInt {
			return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
		}
		if !leftType.Dimension.IsDimensionless() || !rightType.Dimension.IsDimensionless() {
			return Type{}, fmt.Errorf("modulo requires dimensionless Int operands")
		}
		return Type{Base: BaseTypeInt}, nil
	default:
		return Type{}, fmt.Errorf("unsupported operator %q", operator)
	}
}

func (c checker) checkEinsteinBinaryExpr(node ast.BinaryExpr, left ExprType, right ExprType) (ExprType, error) {
	operator := node.Operator
	if left.EinTerm == nil || right.EinTerm == nil {
		return ExprType{}, fmt.Errorf("indexed tensor expressions must appear on both sides of '%s' (left indexed=%t, right indexed=%t)", operator, left.EinTerm != nil, right.EinTerm != nil)
	}
	if operator != "*" && operator != "+" && operator != "-" {
		return ExprType{}, fmt.Errorf("indexed tensor expressions only support '+', '-', and '*' in M36")
	}
	leftLabels := append([]string{}, left.EinTerm.Labels...)
	rightLabels := append([]string{}, right.EinTerm.Labels...)
	if !left.EinTerm.HasLabels {
		var ok bool
		leftLabels, ok = einsteinIndexNames(node.Left)
		if !ok {
			leftLabels = nil
		}
	}
	if !right.EinTerm.HasLabels {
		var ok bool
		rightLabels, ok = einsteinIndexNames(node.Right)
		if !ok {
			rightLabels = nil
		}
	}
	if len(leftLabels) != left.EinTerm.Rank || len(rightLabels) != right.EinTerm.Rank {
		return ExprType{}, fmt.Errorf("indexed tensor expression rank/label metadata mismatch (left rank=%d labels=%d, right rank=%d labels=%d)", left.EinTerm.Rank, len(leftLabels), right.EinTerm.Rank, len(rightLabels))
	}

	resultScalar, err := c.checkBinaryExpr(operator, left.EinTerm.ScalarType, right.EinTerm.ScalarType)
	if err != nil {
		return ExprType{}, err
	}

	var resultLabels []string
	switch operator {
	case "+", "-":
		opName := "EinAdd"
		if operator == "-" {
			opName = "EinSub"
		}
		if left.EinTerm.Rank != right.EinTerm.Rank {
			return ExprType{}, fmt.Errorf("%s requires matching indexed term ranks (left rank=%d, right rank=%d)", opName, left.EinTerm.Rank, right.EinTerm.Rank)
		}
		if left.EinTerm.Rank != 1 && left.EinTerm.Rank != 2 {
			return ExprType{}, fmt.Errorf("%s supports only rank-1 vectors and rank-2 matrices in M36, got rank %d", opName, left.EinTerm.Rank)
		}
		for pos := range leftLabels {
			if leftLabels[pos] != rightLabels[pos] {
				return ExprType{}, fmt.Errorf("%s requires matching free-index order on both terms (left=%s, right=%s)", opName, formatEinsteinLabels(leftLabels), formatEinsteinLabels(rightLabels))
			}
		}
		resultLabels = append([]string{}, leftLabels...)
	case "*":
		ordered := append(append([]string{}, leftLabels...), rightLabels...)
		counts := map[string]int{}
		for _, label := range ordered {
			counts[label]++
		}
		free := make([]string, 0, len(ordered))
		for _, label := range ordered {
			count := counts[label]
			if count > 2 {
				return ExprType{}, fmt.Errorf("index '%s' appears %d times in indexed multiplication %s*%s; only 1 (free) or 2 (contracted) are allowed in M36", label, count, formatEinsteinLabels(leftLabels), formatEinsteinLabels(rightLabels))
			}
			if count == 1 && !containsString(free, label) {
				free = append(free, label)
			}
		}
		if len(free) > 2 {
			return ExprType{}, fmt.Errorf("indexed multiplication result rank %d is not supported in M36; rank-N tensors are deferred", len(free))
		}
		resultLabels = free
	}

	result := ExprType{ValueType: resultScalar}
	switch len(resultLabels) {
	case 0:
		return result, nil
	case 1:
		result.ValueType = Type{Base: resultScalar.Base, Dimension: resultScalar.Dimension, IsVector: true}
	case 2:
		result.ValueType = Type{Base: resultScalar.Base, Dimension: resultScalar.Dimension, IsMatrix: true}
	default:
		return ExprType{}, fmt.Errorf("indexed expression result rank %d is not supported in M36", len(resultLabels))
	}
	result.EinTerm = &einsteinTermType{ScalarType: resultScalar, Rank: len(resultLabels), Labels: resultLabels, HasLabels: true}
	return result, nil
}

func formatEinsteinLabels(labels []string) string {
	if len(labels) == 0 {
		return "[]"
	}
	return "[" + strings.Join(labels, ",") + "]"
}

func containsString(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

func einsteinIndexNames(expr ast.Expr) ([]string, bool) {
	indexExpr, ok := expr.(ast.IndexExpr)
	if !ok || len(indexExpr.Indices) == 0 {
		return nil, false
	}
	labels := make([]string, 0, len(indexExpr.Indices))
	for _, idx := range indexExpr.Indices {
		ident, ok := idx.(ast.IdentifierExpr)
		if !ok {
			return nil, false
		}
		labels = append(labels, ident.Name)
	}
	return labels, true
}

func (c checker) checkLinearAlgebraBinaryExpr(operator string, leftType Type, rightType Type) (Type, error) {
	isLeftContainer := leftType.IsVector || leftType.IsMatrix
	isRightContainer := rightType.IsVector || rightType.IsMatrix
	leftScalar := Type{Base: leftType.Base, Dimension: leftType.Dimension}
	rightScalar := Type{Base: rightType.Base, Dimension: rightType.Dimension}

	if operator == "@" {
		if leftType.IsMatrix && rightType.IsMatrix {
			result, err := c.checkBinaryExpr("*", leftScalar, rightScalar)
			if err != nil {
				return Type{}, err
			}
			return Type{Base: result.Base, Dimension: result.Dimension, IsMatrix: true}, nil
		}
		if leftType.IsMatrix && rightType.IsVector {
			result, err := c.checkBinaryExpr("*", leftScalar, rightScalar)
			if err != nil {
				return Type{}, err
			}
			return Type{Base: result.Base, Dimension: result.Dimension, IsVector: true}, nil
		}
		if leftType.IsVector && rightType.IsMatrix {
			result, err := c.checkBinaryExpr("*", leftScalar, rightScalar)
			if err != nil {
				return Type{}, err
			}
			return Type{Base: result.Base, Dimension: result.Dimension, IsVector: true}, nil
		}
		if leftType.IsVector && rightType.IsVector {
			result, err := c.checkBinaryExpr("*", leftScalar, rightScalar)
			if err != nil {
				return Type{}, err
			}
			return Type{Base: result.Base, Dimension: result.Dimension}, nil
		}
		return Type{}, fmt.Errorf("operator '@' not defined for %s and %s", leftType, rightType)
	}

	if isLeftContainer && isRightContainer {
		if leftType.IsVector != rightType.IsVector || leftType.IsMatrix != rightType.IsMatrix {
			return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
		}
		result, err := c.checkBinaryExpr(operator, leftScalar, rightScalar)
		if err != nil {
			return Type{}, err
		}
		result.IsVector = leftType.IsVector
		result.IsMatrix = leftType.IsMatrix
		return result, nil
	}

	if (operator == "+" || operator == "-" || operator == "*" || operator == "/") && isLeftContainer && isNumericScalar(rightType) {
		result, err := c.checkBinaryExpr(operator, leftScalar, rightScalar)
		if err != nil {
			return Type{}, err
		}
		result.IsVector = leftType.IsVector
		result.IsMatrix = leftType.IsMatrix
		return result, nil
	}
	if (operator == "+" || operator == "-" || operator == "*" || operator == "/") && isRightContainer && isNumericScalar(leftType) {
		result, err := c.checkBinaryExpr(operator, leftScalar, rightScalar)
		if err != nil {
			return Type{}, err
		}
		result.IsVector = rightType.IsVector
		result.IsMatrix = rightType.IsMatrix
		return result, nil
	}
	return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
}

func (c checker) checkArrayBinaryExpr(operator string, leftType Type, rightType Type) (Type, error) {
	if operator == "@" {
		return Type{}, fmt.Errorf("operator '@' not defined for %s and %s", leftType, rightType)
	}
	if operator == "%" {
		return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
	}
	if leftType.IsArray && rightType.IsArray {
		if leftType.ArrayDepth != rightType.ArrayDepth {
			return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
		}
		leftElementType := peelArrayType(leftType)
		rightElementType := peelArrayType(rightType)
		if leftElementType.Base == BaseTypeBool || leftElementType.Base == BaseTypeString || leftElementType.Base == BaseTypeError ||
			rightElementType.Base == BaseTypeBool || rightElementType.Base == BaseTypeString || rightElementType.Base == BaseTypeError {
			return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
		}
		result, err := c.checkBinaryExpr(operator, leftElementType, rightElementType)
		if err != nil {
			return Type{}, err
		}
		return withArrayDepth(result, result.ArrayDepth+1), nil
	}
	if leftType.IsArray && leftType.ArrayDepth == 1 && isNumericScalar(rightType) {
		result, err := c.checkBinaryExpr(operator, peelArrayType(leftType), rightType)
		if err != nil {
			return Type{}, err
		}
		return withArrayDepth(result, 1), nil
	}
	if rightType.IsArray && rightType.ArrayDepth == 1 && isNumericScalar(leftType) {
		result, err := c.checkBinaryExpr(operator, leftType, peelArrayType(rightType))
		if err != nil {
			return Type{}, err
		}
		return withArrayDepth(result, 1), nil
	}
	return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
}

func (c checker) checkComparisonExpr(operator string, leftType Type, rightType Type) (Type, error) {
	if leftType.Name != "" && leftType.Base != "" && !leftType.IsArray {
		leftType.Name = ""
	}
	if rightType.Name != "" && rightType.Base != "" && !rightType.IsArray {
		rightType.Name = ""
	}
	if isOrderingOperator(operator) && (leftType == (Type{Base: BaseTypeBool}) || leftType == (Type{Base: BaseTypeString}) || leftType == (Type{Base: BaseTypeBytes})) && leftType == rightType {
		return Type{}, fmt.Errorf("operator %q not defined for %s", operator, leftType)
	}
	if leftType.IsArray || rightType.IsArray {
		if leftType.IsArray && rightType.IsArray {
			return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
		}
		if leftType.IsArray && leftType.ArrayDepth == 1 {
			_, err := c.checkComparisonExpr(operator, peelArrayType(leftType), rightType)
			if err != nil {
				return Type{}, err
			}
			return withArrayDepth(Type{Base: BaseTypeBool}, 1), nil
		}
		if rightType.IsArray && rightType.ArrayDepth == 1 {
			_, err := c.checkComparisonExpr(operator, leftType, peelArrayType(rightType))
			if err != nil {
				return Type{}, err
			}
			return withArrayDepth(Type{Base: BaseTypeBool}, 1), nil
		}
		return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
	}
	if leftType.IsVector || rightType.IsVector || leftType.IsMatrix || rightType.IsMatrix || leftType.Base == BaseTypeBytes || rightType.Base == BaseTypeBytes || leftType.Base == BaseTypeRange || rightType.Base == BaseTypeRange || leftType.Base == BaseTypeError || rightType.Base == BaseTypeError {
		return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
	}

	if isRealNumericScalar(leftType) && isRealNumericScalar(rightType) {
		if leftType.Dimension != rightType.Dimension {
			return Type{}, fmt.Errorf("cannot compare %s and %s", leftType, rightType)
		}
		return Type{Base: BaseTypeBool}, nil
	}

	if isEqualityOperator(operator) {
		if isComplexScalar(leftType) && isComplexScalar(rightType) {
			return Type{Base: BaseTypeBool}, nil
		}
		if leftType == (Type{Base: BaseTypeBool}) && rightType == (Type{Base: BaseTypeBool}) {
			return Type{Base: BaseTypeBool}, nil
		}
		if leftType == (Type{Base: BaseTypeString}) && rightType == (Type{Base: BaseTypeString}) {
			return Type{Base: BaseTypeBool}, nil
		}
		if leftType.Name != "" && rightType.Name != "" {
			if isEnumType(c, leftType) && isEnumType(c, rightType) {
				if leftType.Name != rightType.Name {
					return Type{}, fmt.Errorf("operator %q requires matching enum types", operator)
				}
				return Type{Base: BaseTypeBool}, nil
			}
		}
	}

	if isOrderingOperator(operator) && (leftType == (Type{Base: BaseTypeBool}) || leftType == (Type{Base: BaseTypeString}) || leftType == (Type{Base: BaseTypeBytes}) || isEnumType(c, leftType)) && leftType == rightType {
		return Type{}, fmt.Errorf("operator %q not defined for %s", operator, leftType)
	}
	return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
}

func isEnumType(c checker, valueType Type) bool {
	if valueType.IsArray || valueType.Name == "" {
		return false
	}
	_, ok := c.lookupEnum(valueType.Name)
	return ok
}

func (c checker) lookupRecord(typeName string) (recordInfo, bool) {
	if pkgName, localName, ok := splitQualifiedTypeName(typeName); ok {
		imported, exists := c.importedPackages[pkgName]
		if !exists {
			return recordInfo{}, false
		}
		recordDecl, exists := imported.records[localName]
		if exists {
			fields := make(map[string]Type, len(recordDecl.fields))
			for name, fieldType := range recordDecl.fields {
				fields[name] = c.qualifyImportedType(pkgName, fieldType)
			}
			recordDecl.fields = fields
		}
		return recordDecl, exists
	}
	recordDecl, exists := c.records[typeName]
	return recordDecl, exists
}

func (c checker) lookupEnum(typeName string) (enumInfo, bool) {
	if isOptionTypeName(typeName) {
		return c.optionEnumInfo(typeName)
	}
	if pkgName, localName, ok := splitQualifiedTypeName(typeName); ok {
		imported, exists := c.importedPackages[pkgName]
		if !exists {
			return enumInfo{}, false
		}
		enumDecl, exists := imported.enums[localName]
		return enumDecl, exists
	}
	enumDecl, exists := c.enums[typeName]
	return enumDecl, exists
}

func (c checker) isKnownTypeName(typeName string) bool {
	if _, exists := c.lookupRecord(typeName); exists {
		return true
	}
	if _, exists := c.lookupEnum(typeName); exists {
		return true
	}
	return false
}

func (c checker) flattenEnumTypeName(expr ast.Expr) (string, bool) {
	fieldAccess, ok := expr.(ast.FieldAccessExpr)
	if !ok {
		return "", false
	}
	pkgIdentifier, ok := fieldAccess.Target.(ast.IdentifierExpr)
	if !ok {
		return "", false
	}
	return pkgIdentifier.Name + "." + fieldAccess.Field, true
}

func (c checker) flattenQualifiedFunctionName(expr ast.FieldAccessExpr) (string, string, bool) {
	pkgIdentifier, ok := expr.Target.(ast.IdentifierExpr)
	if !ok {
		return "", "", false
	}
	return pkgIdentifier.Name, expr.Field, true
}

func flattenFieldAccessChain(expr ast.Expr) (string, bool) {
	switch node := expr.(type) {
	case ast.IdentifierExpr:
		return node.Name, true
	case ast.FieldAccessExpr:
		left, ok := flattenFieldAccessChain(node.Target)
		if !ok {
			return "", false
		}
		return left + "." + node.Field, true
	default:
		return "", false
	}
}

func chainRoot(chain string) string {
	dot := strings.Index(chain, ".")
	if dot < 0 {
		return chain
	}
	return chain[:dot]
}

func chainParentPath(chain string) string {
	dot := strings.LastIndex(chain, ".")
	if dot < 0 {
		return chain
	}
	return chain[:dot]
}

func (c checker) missingFieldError(recordName string, field string, chain string, includeChain bool) error {
	message := fmt.Sprintf("record has no field '%s'", field)
	if includeChain {
		message += fmt.Sprintf("\nwhile resolving '%s'", chain)
	}
	if recordDecl, ok := c.lookupRecord(recordName); ok {
		fields := make([]string, 0, len(recordDecl.fields))
		for name := range recordDecl.fields {
			fields = append(fields, name)
		}
		slices.Sort(fields)
		message += fmt.Sprintf("\navailable fields: %s", strings.Join(fields, ", "))
	}
	return errors.New(message)
}

func missingTypeFieldError(typeName string, field string, chain string, includeChain bool) error {
	message := fmt.Sprintf("type '%s' has no field '%s'", typeName, field)
	if includeChain {
		message += fmt.Sprintf("\nwhile resolving '%s'", chain)
	}
	return errors.New(message)
}

func splitQualifiedTypeName(typeName string) (string, string, bool) {
	if isOptionTypeName(typeName) {
		// The dots in an option type's name belong to its payload type.
		return "", "", false
	}
	dot := strings.Index(typeName, ".")
	if dot <= 0 || dot == len(typeName)-1 {
		return "", "", false
	}
	if strings.Contains(typeName[dot+1:], ".") {
		return "", "", false
	}
	return typeName[:dot], typeName[dot+1:], true
}

func isComparisonOperator(operator string) bool {
	return isEqualityOperator(operator) || isOrderingOperator(operator)
}

func isEqualityOperator(operator string) bool {
	return operator == "==" || operator == "!="
}

func isOrderingOperator(operator string) bool {
	return operator == "<" || operator == "<=" || operator == ">" || operator == ">="
}

func isNumericBaseType(baseType BaseType) bool {
	return baseType == BaseTypeInt || baseType == BaseTypeFloat || baseType == BaseTypeComplex
}

func isDimensionCapableBaseType(baseType BaseType) bool {
	return baseType == BaseTypeInt || baseType == BaseTypeFloat
}

func isNumericScalar(valueType Type) bool {
	return !valueType.IsArray && !valueType.IsVector && !valueType.IsMatrix && isNumericBaseType(valueType.Base)
}

func isRealNumericScalar(valueType Type) bool {
	return !valueType.IsArray && !valueType.IsVector && !valueType.IsMatrix && (valueType.Base == BaseTypeInt || valueType.Base == BaseTypeFloat)
}

func isComplexScalar(valueType Type) bool {
	return !valueType.IsArray && !valueType.IsVector && !valueType.IsMatrix && valueType.Base == BaseTypeComplex
}

func formatDimension(dim dimension.Dimension) string {
	if dim.IsDimensionless() {
		return "dimensionless"
	}
	return dim.String()
}

func operatorName(operator string) string {
	switch operator {
	case "+":
		return "add"
	case "-":
		return "subtract"
	default:
		return operator
	}
}

func isAssignable(actual Type, expected Type) bool {
	if actual == expected {
		return true
	}
	if actual.Base == BaseTypeUI && expected.Base == BaseTypeUI && actual.Name == "" && expected.Name == "" {
		shape, expectedShape := actual, expected
		shape.UIMessage, expectedShape.UIMessage = "", ""
		return shape == expectedShape && uiMessageAssignable(actual.UIMessage, expected.UIMessage)
	}
	if actual.Tuple != nil || expected.Tuple != nil {
		if actual.Tuple == nil || expected.Tuple == nil {
			return false
		}
		if len(actual.Tuple.Elements) != len(expected.Tuple.Elements) {
			return false
		}
		for i := range actual.Tuple.Elements {
			if !isAssignable(actual.Tuple.Elements[i], expected.Tuple.Elements[i]) {
				return false
			}
		}
		return true
	}
	if actual.IsFlowInstance || expected.IsFlowInstance {
		return actual.IsFlowInstance && expected.IsFlowInstance && actual.FlowResultType == expected.FlowResultType
	}
	if actual.Name != "" || expected.Name != "" {
		if actual.Name == expected.Name {
			return true
		}
		// A scalar refined value may be used as its underlying representation.
		// Arrays are intentionally invariant because mutable array storage would
		// otherwise allow an unchecked base value to enter refined storage.
		if actual.Name != "" && actual.Base != "" && expected.Name == "" && !actual.IsArray && !actual.IsVector && !actual.IsMatrix {
			underlying := actual
			underlying.Name = ""
			return isAssignable(underlying, expected)
		}
		if actual.IsArray == expected.IsArray && actual.ArrayDepth == expected.ArrayDepth && actual.IsVector == expected.IsVector && actual.IsMatrix == expected.IsMatrix && actual.Dimension == expected.Dimension {
			if strings.HasSuffix(actual.Name, "."+expected.Name) || strings.HasSuffix(expected.Name, "."+actual.Name) {
				return true
			}
		}
		return false
	}
	if actual.IsArray != expected.IsArray || actual.ArrayDepth != expected.ArrayDepth || actual.IsVector != expected.IsVector || actual.IsMatrix != expected.IsMatrix || actual.Dimension != expected.Dimension {
		return false
	}
	return (actual.Base == BaseTypeInt && expected.Base == BaseTypeFloat) ||
		(isRealNumericScalar(actual) && isComplexScalar(expected))
}

func (c checker) admitRefined(scope *scope, expr ast.Expr, actual Type, expected Type) error {
	if isAssignable(actual, expected) {
		return nil
	}
	refinement, ok := c.lookupRefinement(expected.Name)
	if !ok || expected.IsArray || expected.IsVector || expected.IsMatrix {
		return fmt.Errorf("expected %s, got %s", expected, actual)
	}
	if !isAssignable(actual, refinement.base) || actual.Name != "" {
		return fmt.Errorf("expected %s, got %s", expected, actual)
	}
	candidate, known := c.evalConstantExpr(scope, expr)
	if !known {
		return fmt.Errorf("implicit base-to-refined conversion from %s to %s is not allowed because membership is unproven; use %s(value)? (or !/match) for explicit checked construction", actual, expected, expected.Name)
	}
	proofScope := newScope(scope)
	proofScope.defineConstant("Self", candidate)
	for _, requirement := range refinement.requirements {
		result, evaluable := c.evalConstantExpr(proofScope, requirement.Condition)
		if !evaluable || result.kind != constantBool {
			return fmt.Errorf("construction of refined concept %s from %s is not provable by the bounded evaluator; use %s(value)? for explicit checked construction", expected.Name, formatRequirementExpr(expr), expected.Name)
		}
		if !result.boolean {
			explanation := requirement.Explanation
			if explanation == "" {
				explanation = "requirement was not satisfied"
			}
			return fmt.Errorf("invalid compile-time-known construction of refined concept %s from %s: %s (failed requirement: %s)", expected.Name, formatRequirementExpr(expr), explanation, formatRequirementExpr(requirement.Condition))
		}
	}
	return nil
}

func (c checker) isRefinedExpected(expected Type) bool {
	_, ok := c.lookupRefinement(expected.Name)
	return ok
}

func (c checker) lookupRefinement(name string) (refinementInfo, bool) {
	if pkgName, localName, qualified := splitQualifiedTypeName(name); qualified {
		imported, ok := c.importedPackages[pkgName]
		if !ok {
			return refinementInfo{}, false
		}
		info, ok := imported.refinements[localName]
		return info, ok
	}
	info, ok := c.refinements[name]
	return info, ok
}

func isComplexCompatibleScalar(valueType Type) bool {
	return isRealNumericScalar(valueType) || isComplexScalar(valueType)
}

func checkComplexBinaryExpr(operator string, leftType Type, rightType Type) (Type, error) {
	if !isComplexCompatibleScalar(leftType) || !isComplexCompatibleScalar(rightType) {
		return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
	}
	switch operator {
	case "+", "-", "*", "/":
		return Type{Base: BaseTypeComplex}, nil
	default:
		return Type{}, fmt.Errorf("operator %q not defined for %s and %s", operator, leftType, rightType)
	}
}

// registerWrapperFunctionSignatures makes the functions that the package
// manifest declares callable. Such a function is native code behind a
// sidecar: the manifest entry is its whole definition, in both lanes. A
// source function of the same name would be a second definition, which one
// lane would run and the other would not, so it is an error.
//
// The bodyless `go fn` declaration of an OctGo companion is not a second
// definition. It has no body; the OctGo host derives the wrapper entry from
// it, and the declaration stays the signature that calls are checked against.
func (c checker) registerWrapperFunctionSignatures(pkg project.Package) error {
	hasBody := make(map[string]bool, len(pkg.Functions))
	for _, declared := range pkg.Functions {
		if !declared.IsGoImport {
			hasBody[declared.Name] = true
		}
	}
	for _, wrapper := range pkg.Wrappers {
		for _, fn := range wrapper.Functions {
			if hasBody[fn.OctName] {
				return fmt.Errorf("function %s.%s has two definitions: a source body, and an entry in wrapper %q of the package manifest. A wrapper function is defined by its manifest entry alone. To put Oct code in front of it, give the manifest entry a name of its own and call that from the source function", pkg.Name, fn.OctName, wrapper.Name)
			}
			if _, exists := c.functions[fn.OctName]; exists {
				continue
			}
			parameters := make([]Type, 0, len(fn.Args))
			for _, arg := range fn.Args {
				argType, err := c.resolveWrapperManifestType(arg, false)
				if err != nil {
					return fmt.Errorf("wrapper function %s.%s argument type %s: %w", pkg.Name, fn.OctName, arg, err)
				}
				parameters = append(parameters, argType)
			}
			returnType, err := c.resolveWrapperManifestType(fn.Return, true)
			if err != nil {
				return fmt.Errorf("wrapper function %s.%s return type %s: %w", pkg.Name, fn.OctName, fn.Return, err)
			}
			sig := functionSignature{parameters: parameters, returnType: returnType, isFallible: fn.Fallible}
			c.wrapperFunctions[fn.OctName] = sig
		}
	}
	return nil
}

func (c checker) resolveWrapperManifestType(input string, allowVoid bool) (Type, error) {
	ref, err := wrapperManifestTypeRef(input)
	if err != nil {
		return Type{}, err
	}
	// A manifest may qualify a type of its own package with the package's
	// name, as it must for the wire.
	if ref.Package == c.packageName {
		ref.Package = ""
	}
	return c.resolveType(ref, allowVoid)
}

func wrapperManifestTypeRef(input string) (ast.TypeRef, error) {
	arrayDepth := 0
	for strings.HasSuffix(input, "[]") {
		arrayDepth++
		input = strings.TrimSuffix(input, "[]")
	}
	ref := ast.TypeRef{ArrayDepth: arrayDepth, IsArray: arrayDepth > 0}
	if left := strings.Index(input, "<"); left >= 0 {
		if !strings.HasSuffix(input, ">") {
			return ast.TypeRef{}, fmt.Errorf("invalid dimension-qualified type syntax: %s", input)
		}
		dimName := input[left+1 : len(input)-1]
		dim, ok := dimension.FromBaseName(dimName)
		if !ok {
			return ast.TypeRef{}, fmt.Errorf("unknown dimension: %s", dimName)
		}
		ref.HasUnit = true
		ref.Dimension = dim
		input = input[:left]
	}
	parts := strings.Split(input, ".")
	switch len(parts) {
	case 1:
		ref.Name = parts[0]
	case 2:
		ref.Package = parts[0]
		ref.Name = parts[1]
	default:
		return ast.TypeRef{}, fmt.Errorf("unsupported manifest type %s", input)
	}
	if ref.Name == "" {
		return ast.TypeRef{}, fmt.Errorf("empty manifest type")
	}
	return ref, nil
}
