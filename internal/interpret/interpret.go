package interpret

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/cmplx"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"

	"github.com/yuechen-li-dev/oct/internal/ast"
	"github.com/yuechen-li-dev/oct/internal/batchcapture"
	"github.com/yuechen-li-dev/oct/internal/batchplan"
	"github.com/yuechen-li-dev/oct/internal/builtin"
	"github.com/yuechen-li-dev/oct/internal/dimension"
	"github.com/yuechen-li-dev/oct/internal/fft"
	"github.com/yuechen-li-dev/oct/internal/layoutcontract"
	machinauiir "github.com/yuechen-li-dev/oct/internal/machina/uiir"
	"github.com/yuechen-li-dev/oct/internal/octagon"
	"github.com/yuechen-li-dev/oct/internal/project"
)

func markdownNormalizeInline(text string) string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.ReplaceAll(normalized, "\n", " ")
	return strings.TrimSpace(normalized)
}

func markdownEscapeTableCell(text string) string {
	return strings.ReplaceAll(markdownNormalizeInline(text), "|", "\\|")
}

func markdownLongestBacktickRun(text string) int {
	longest := 0
	current := 0
	for _, r := range text {
		if r == '`' {
			current++
			if current > longest {
				longest = current
			}
			continue
		}
		current = 0
	}
	return longest
}

func markdownCodeFence(language string, body []string) string {
	longest := markdownLongestBacktickRun(strings.TrimSpace(language))
	for _, line := range body {
		if run := markdownLongestBacktickRun(line); run > longest {
			longest = run
		}
	}
	fenceLength := 3
	if longest+1 > fenceLength {
		fenceLength = longest + 1
	}
	return strings.Repeat("`", fenceLength)
}

func markdownFlattenBlocks(value Value, callee string) ([]string, error) {
	if value.Kind != ValueArray {
		return nil, fmt.Errorf("runtime invariant violation: %s expects String[][]", callee)
	}
	out := []string{}
	for _, block := range value.Array {
		if block.Kind != ValueArray {
			return nil, fmt.Errorf("runtime invariant violation: %s expects String[][]", callee)
		}
		if len(block.Array) == 0 {
			continue
		}
		lines := make([]string, 0, len(block.Array))
		for _, ln := range block.Array {
			if ln.Kind != ValueString {
				return nil, fmt.Errorf("runtime invariant violation: %s expects String[][]", callee)
			}
			lines = append(lines, ln.Text)
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, lines...)
	}
	return out, nil
}

type ValueKind string

const (
	ValueInt     ValueKind = "Int"
	ValueFloat   ValueKind = "Float"
	ValueComplex ValueKind = "Complex"
	ValueBool    ValueKind = "Bool"
	ValueArray   ValueKind = "Array"
	ValueRange   ValueKind = "Range"
	ValueString  ValueKind = "String"
	ValueBytes   ValueKind = "Bytes"
	ValueError   ValueKind = "Error"
	ValueRecord  ValueKind = "Record"
	ValueEnum    ValueKind = "Enum"
	ValueVector  ValueKind = "Vector"
	ValueMatrix  ValueKind = "Matrix"
	ValueFunc    ValueKind = "Function"
	ValueFlow    ValueKind = "FlowInstance"
	ValueUI      ValueKind = "UI"
	ValueIndex   ValueKind = "Index"
	ValueDiffOp  ValueKind = "DiffOp"
	ValueFieldOp ValueKind = "FieldOp"
	ValueTuple   ValueKind = "Tuple"
)

type Value struct {
	Kind        ValueKind
	Dimension   dimension.Dimension
	Int         int64
	Float       float64
	Complex     complex128
	Bool        bool
	Text        string
	Bytes       []byte
	Array       []Value
	Vector      []Value
	Matrix      MatrixValue
	Range       RangeValue
	Error       ErrorValue
	Record      RecordValue
	Enum        EnumValue
	Function    FunctionValue
	Flow        *FlowRuntimeInstance
	UI          *machinauiir.Node
	DiffOp      DifferentialOpValue
	FieldOp     FieldOpValue
	Tuple       []Value
	StaticField *staticFieldOrigin
}

type DifferentialOpValue struct {
	Operator string
	Operand  *Value
}

type FieldOpValue struct {
	Operator string
	Left     *Value
	Right    *Value
}

type ErrorValue struct {
	Message string
}

type RangeValue struct {
	Start    int64
	HasStart bool
	End      int64
	HasEnd   bool
	Step     int64
	HasStep  bool
}

type RecordValue struct {
	TypeName      string
	FieldOrder    []string
	Fields        map[string]Value
	StaticSubject layoutcontract.DataSubjectRef
	StaticRow     int
	StaticExtent  int
	HasStaticRow  bool
}

type EnumValue struct {
	TypeName string
	Variant  string
	Payload  *Value
}

type MatrixValue struct {
	Rows     int
	Cols     int
	Elements []Value
}

type FunctionValue struct {
	Key       string
	Anonymous *AnonymousFunctionValue
	// Variant is set for a payload variant used as a function value,
	// `Msg.SetAudio`: calling it builds the variant around its argument.
	Variant *EnumValue
}

type AnonymousFunctionValue struct {
	Expression ast.FunctionExpr
	Package    string
	Captures   []CapturedValue
}

type CapturedValue struct {
	Name  string
	Value Value
}

type FlowRuntimeInstance struct {
	Decl             ast.FlowDecl
	Package          string
	RootEnv          *environment
	StateEnv         *environment
	CurrentState     string
	HasResumeTarget  bool
	ResumeTarget     string
	InstructionIndex int
	Completed        bool
	Result           Value
	LastYield        Value
	HasYield         bool
	StateHistory     []string
	UtilityWhenSites map[int]utilityWhenSiteState
	DirtyBoardFields map[string]struct{}
}

// utilityWhenSiteState is what a `when policy` site remembers between
// evaluations: the arm it is committed to, the score that arm was committed
// with, and for how many evaluations it has held.
//
// The commitment is to an arm of the `when`, identified by its position, and
// not to the value that arm produced. An arm whose value changes from one
// evaluation to the next is still the same choice, and two arms that happen
// to produce equal values are different choices.
type utilityWhenSiteState struct {
	HasCurrent bool
	// Arm is the index of the committed case, or utilityElseArm.
	Arm       int
	CommitAge int64
}

// utilityElseArm identifies the `else` arm of a utility `when`.
const utilityElseArm = -1

func (v Value) String() string {
	switch v.Kind {
	case ValueInt:
		return strconv.FormatInt(v.Int, 10) + builtin.PrintUnitSuffix(v.Dimension.String())
	case ValueFloat:
		return strconv.FormatFloat(v.Float, 'g', -1, 64) + builtin.PrintUnitSuffix(v.Dimension.String())
	case ValueComplex:
		return fmt.Sprintf("Complex{Re:%g, Im:%g}", real(v.Complex), imag(v.Complex))
	case ValueBool:
		return strconv.FormatBool(v.Bool)
	case ValueString:
		return v.Text
	case ValueBytes:
		parts := make([]string, 0, len(v.Bytes))
		for _, b := range v.Bytes {
			parts = append(parts, strconv.FormatInt(int64(b), 10))
		}
		return "bytes[" + strings.Join(parts, ", ") + "]"
	case ValueArray:
		parts := make([]string, 0, len(v.Array))
		for _, element := range v.Array {
			parts = append(parts, element.String())
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case ValueVector:
		parts := make([]string, 0, len(v.Vector))
		for _, element := range v.Vector {
			parts = append(parts, element.String())
		}
		return "vector[" + strings.Join(parts, ", ") + "]"
	case ValueMatrix:
		rows := make([]string, 0, v.Matrix.Rows)
		for r := 0; r < v.Matrix.Rows; r++ {
			parts := make([]string, 0, v.Matrix.Cols)
			for c := 0; c < v.Matrix.Cols; c++ {
				parts = append(parts, v.Matrix.Elements[r*v.Matrix.Cols+c].String())
			}
			rows = append(rows, "["+strings.Join(parts, ", ")+"]")
		}
		return "matrix[" + strings.Join(rows, ", ") + "]"
	case ValueRange:
		start := ""
		if v.Range.HasStart {
			start = fmt.Sprintf("%d", v.Range.Start)
		}
		end := ""
		if v.Range.HasEnd {
			end = fmt.Sprintf("%d", v.Range.End)
		}
		out := start + ".." + end
		if v.Range.HasStep {
			out += fmt.Sprintf(" step %d", v.Range.Step)
		}
		return out
	case ValueError:
		return v.Error.Message
	case ValueRecord:
		parts := make([]string, 0, len(v.Record.FieldOrder))
		for _, fieldName := range v.Record.FieldOrder {
			parts = append(parts, fmt.Sprintf("%s: %s", fieldName, v.Record.Fields[fieldName].String()))
		}
		return fmt.Sprintf("%s{%s}", v.Record.TypeName, strings.Join(parts, ", "))
	case ValueEnum:
		if v.Enum.Payload == nil {
			return fmt.Sprintf("%s.%s", v.Enum.TypeName, v.Enum.Variant)
		}
		return fmt.Sprintf("%s.%s(%s)", v.Enum.TypeName, v.Enum.Variant, v.Enum.Payload.String())
	case ValueFunc:
		if v.Function.Anonymous != nil {
			return "<anonymous function>"
		}
		if v.Function.Variant != nil {
			return v.Function.Variant.TypeName + "." + v.Function.Variant.Variant
		}
		return v.Function.Key
	case ValueFlow:
		if v.Flow == nil {
			return "FlowInstance<invalid>"
		}
		return fmt.Sprintf("FlowInstance<%s>", v.Flow.Decl.ReturnType.Name)
	case ValueUI:
		if v.UI == nil {
			return "UI<invalid>"
		}
		return "UI<" + uiirSignature(withUIIRNodeIDs(v.UI)) + ">"
	case ValueIndex:
		return "Index(" + v.Text + ")"
	case ValueDiffOp:
		if v.DiffOp.Operand == nil {
			return v.DiffOp.Operator + "(<invalid>)"
		}
		return v.DiffOp.Operator + "(" + v.DiffOp.Operand.String() + ")"
	case ValueFieldOp:
		if v.FieldOp.Left == nil || v.FieldOp.Right == nil {
			return "FieldOp(<invalid>)"
		}
		return "(" + v.FieldOp.Left.String() + " " + v.FieldOp.Operator + " " + v.FieldOp.Right.String() + ")"
	case ValueTuple:
		parts := make([]string, 0, len(v.Tuple))
		for _, element := range v.Tuple {
			parts = append(parts, element.String())
		}
		return "tuple(" + strings.Join(parts, ", ") + ")"
	default:
		return "<invalid>"
	}
}

type interpreter struct {
	fftEngine    *fft.Engine
	inPrometheus bool
	// program is what the maps below index. A Json call describes its type
	// from it.
	program                  project.Program
	packageValues            map[string]Value
	functions                map[string]ast.FunctionDecl
	records                  map[string]ast.RecordDecl
	enums                    map[string]ast.EnumDecl
	refinements              map[string]ast.ConceptDecl
	flows                    map[string]ast.FlowDecl
	functionSource           map[string]string
	flowSource               map[string]string
	packageImports           map[string]map[string]struct{}
	stdout                   io.Writer
	workbooks                wrapperHandleStore[*xlsxWorkbook]
	images                   wrapperHandleStore[*wrapperImage]
	pdfPages                 wrapperHandleStore[*wrapperPDFPage]
	uiMounts                 wrapperHandleStore[*uiMount]
	wrappers                 wrapperBuiltinRegistry
	wrapperIndex             interpretedWrapperIndex
	wrapperClients           *interpretedWrapperClientCache
	assertRecorder           func()
	artifactProgressRecorder func(event ArtifactProgressEvent)
	artifactWriteRecorder    func(event ArtifactWriteEvent)
	artifactCapability       ArtifactWriteCapability
	artifactNativeGrant      ArtifactNativeGrant
	requestDiscovery         bool
	artifactSourcePath       string
	artifactPackage          string
	artifactWriteDepth       int
	currentFunctionName      string
	ctx                      context.Context
	staticProofs             *staticProofState
}

type xlsxWorkbook struct {
	file *excelize.File
}

type ExecuteOptions struct {
	OutputPathPrefix         string
	AssertionRecorder        func()
	ArtifactProgressRecorder func(event ArtifactProgressEvent)
	ArtifactWriteRecorder    func(event ArtifactWriteEvent)
	ArtifactCapability       ArtifactWriteCapability
	ArtifactNativeGrant      ArtifactNativeGrant
	RequestDiscovery         bool
	ArtifactSourcePath       string
	ArtifactPackage          string
	Context                  context.Context
}

type ArtifactProgressEvent struct {
	Kind     string
	Function string
	Label    string
	Current  int64
	Total    int64
}

// ArtifactWriteEvent reports an output declared through the build-time artifact
// capability after its path has been validated and routed to staging.
type ArtifactWriteEvent struct {
	Function   string
	SourcePath string
	Path       string
}

type SkipTestError struct {
	Reason string
}

func (e SkipTestError) Error() string {
	return fmt.Sprintf("test skipped: %s", e.Reason)
}

type environment struct {
	parent *environment
	values map[string]binding
}

type binding struct {
	value   Value
	mutable bool
	// declared is the type a `var` was written with, when it was written with
	// one. A later assignment conforms its value to it.
	declared *ast.TypeRef
}

type stmtResult struct {
	value    Value
	returned bool
}

type evalResult struct {
	value    Value
	hasError bool
	errorVal Value
	einTerm  *einsteinIndexedTerm
}

type einsteinIndexedTerm struct {
	value  Value
	labels []string
	rank   int
}

func einsteinTermForValue(value Value, labels []string) *einsteinIndexedTerm {
	switch value.Kind {
	case ValueVector:
		return &einsteinIndexedTerm{value: value, labels: labels, rank: 1}
	case ValueMatrix:
		return &einsteinIndexedTerm{value: value, labels: labels, rank: 2}
	default:
		return nil
	}
}

type callResult struct {
	value    Value
	hasError bool
	errorVal Value
}

func ExecuteMain(program project.Program, stdout io.Writer) (Value, error) {
	interpreter, err := newInterpreter(program, stdout)
	if err != nil {
		return Value{}, err
	}
	defer interpreter.close()

	mainFunction, err := interpreter.findMain(program.Entry)
	if err != nil {
		return Value{}, err
	}

	result, err := interpreter.executeFunction(mainFunction, program.Entry, nil)
	if err != nil {
		return Value{}, err
	}
	if result.hasError {
		return Value{}, fmt.Errorf("fatal error: %s", result.errorVal.Error.Message)
	}
	return result.value, nil
}

func ExecuteFunction(program project.Program, pkgName string, functionName string, stdout io.Writer) error {
	return ExecuteFunctionWithArgsAndOptions(program, pkgName, functionName, nil, stdout, ExecuteOptions{})
}

func ExecuteFunctionWithArgs(program project.Program, pkgName string, functionName string, arguments []Value, stdout io.Writer) error {
	return ExecuteFunctionWithArgsAndOptions(program, pkgName, functionName, arguments, stdout, ExecuteOptions{})
}

func ExecuteFunctionWithArgsAndOptions(program project.Program, pkgName string, functionName string, arguments []Value, stdout io.Writer, options ExecuteOptions) error {
	_, err := CallFunctionWithArgsAndOptions(program, pkgName, functionName, arguments, stdout, options)
	return err
}

func CallFunctionWithArgsAndOptions(program project.Program, pkgName string, functionName string, arguments []Value, stdout io.Writer, options ExecuteOptions) (Value, error) {
	clearPrefix := func() {}
	if options.OutputPathPrefix != "" {
		clearPrefix = SetOutputPathPrefix(options.OutputPathPrefix)
	}
	defer clearPrefix()

	interpreter, err := newInterpreter(program, stdout)
	if err != nil {
		return Value{}, err
	}
	defer interpreter.close()
	interpreter.assertRecorder = options.AssertionRecorder
	interpreter.artifactProgressRecorder = options.ArtifactProgressRecorder
	interpreter.artifactWriteRecorder = options.ArtifactWriteRecorder
	interpreter.artifactCapability = options.ArtifactCapability
	interpreter.artifactNativeGrant = options.ArtifactNativeGrant
	interpreter.requestDiscovery = options.RequestDiscovery
	interpreter.artifactSourcePath = options.ArtifactSourcePath
	interpreter.artifactPackage = options.ArtifactPackage
	interpreter.ctx = options.Context
	interpreter.currentFunctionName = functionName
	key := pkgName + "." + functionName
	function, ok := interpreter.functions[key]
	if !ok {
		return Value{}, fmt.Errorf("missing function %s", key)
	}
	if len(function.Parameters) != len(arguments) {
		return Value{}, fmt.Errorf("test function %s expects %d arguments, got %d", key, len(function.Parameters), len(arguments))
	}
	result, err := interpreter.executeFunction(function, pkgName, arguments)
	if err != nil {
		return Value{}, err
	}
	if result.hasError {
		return Value{}, fmt.Errorf("fatal error: %s", result.errorVal.Error.Message)
	}
	return result.value, nil
}

// CallFunctionValue calls an Oct function value (a named function, an
// anonymous function with its captures, or a payload variant) with
// arguments. Machina UI inputs use it to build the message for a proposed
// value.
func CallFunctionValue(program project.Program, pkgName string, function Value, arguments []Value, stdout io.Writer) (Value, error) {
	if function.Kind != ValueFunc {
		return Value{}, fmt.Errorf("runtime invariant violation: CallFunctionValue expects a function value, got %s", function.Kind)
	}
	interpreter, err := newInterpreter(program, stdout)
	if err != nil {
		return Value{}, err
	}
	defer interpreter.close()
	result, err := interpreter.invokeFunctionValue(function.Function, pkgName, arguments)
	if err != nil {
		return Value{}, err
	}
	if result.hasError {
		return Value{}, fmt.Errorf("fatal error: %s", result.errorVal.Error.Message)
	}
	return result.value, nil
}

type FlowRunResult struct {
	Result       Value
	Completed    bool
	Suspended    bool
	Steps        int
	FinalState   string
	StateHistory []string
}

type SuspendedFlowRunResult struct {
	FlowRunResult
	instance *FlowRuntimeInstance
}

func (r SuspendedFlowRunResult) ExportCheckpoint(options FlowCheckpointOptions) (FlowCheckpoint, error) {
	if options.StepCount == 0 {
		options.StepCount = r.Steps
	}
	return ExportFlowCheckpoint(r.instance, options)
}

func RunFlowToCompletionWithOptions(program project.Program, pkgName string, flowName string, maxSteps int, stdout io.Writer, options ExecuteOptions) (FlowRunResult, error) {
	result, err := RunFlowToSuspensionWithOptions(program, pkgName, flowName, maxSteps, stdout, options)
	return result.FlowRunResult, err
}

func RunFlowToSuspensionWithOptions(program project.Program, pkgName string, flowName string, maxSteps int, stdout io.Writer, options ExecuteOptions) (SuspendedFlowRunResult, error) {
	if maxSteps <= 0 {
		return SuspendedFlowRunResult{}, fmt.Errorf("flow %q MaxSteps must be positive", flowName)
	}
	interpreter, err := newInterpreter(program, stdout)
	if err != nil {
		return SuspendedFlowRunResult{}, err
	}
	defer interpreter.close()
	interpreter.assertRecorder = options.AssertionRecorder
	interpreter.artifactProgressRecorder = options.ArtifactProgressRecorder
	interpreter.ctx = options.Context
	key := pkgName + "." + flowName
	flow, ok := interpreter.flows[key]
	if !ok {
		return SuspendedFlowRunResult{}, fmt.Errorf("missing flow %s", key)
	}
	if len(flow.Parameters) != 0 {
		return SuspendedFlowRunResult{}, fmt.Errorf("flow %q must take no arguments for oct make FlowTarget M0", flowName)
	}
	if flow.ReturnType.Name != "Int" || flow.ReturnType.IsArray || flow.ReturnType.ArrayDepth > 0 {
		return SuspendedFlowRunResult{}, fmt.Errorf("flow %q must return Int for oct make FlowTarget M0", flowName)
	}
	instance := interpreter.instantiateFlow(flow, pkgName, nil)
	total := 0
	for !instance.Completed {
		if err := interpreter.checkCancelled(); err != nil {
			return SuspendedFlowRunResult{}, err
		}
		remaining := maxSteps - total
		if remaining <= 0 {
			return suspendedFlowRunResult(instance, total, false), fmt.Errorf("flow %q exceeded MaxSteps %d", flowName, maxSteps)
		}
		steps, exhausted, suspended, err := interpreter.stepFlowWithTransitionLimit(instance, remaining)
		total += steps
		if err != nil {
			return suspendedFlowRunResult(instance, total, false), err
		}
		if exhausted {
			return suspendedFlowRunResult(instance, total, false), fmt.Errorf("flow %q exceeded MaxSteps %d", flowName, maxSteps)
		}
		if suspended {
			return suspendedFlowRunResult(instance, total, true), nil
		}
	}
	return suspendedFlowRunResult(instance, total, false), nil
}

func suspendedFlowRunResult(instance *FlowRuntimeInstance, steps int, suspended bool) SuspendedFlowRunResult {
	return SuspendedFlowRunResult{FlowRunResult: flowRunResult(instance, steps, suspended), instance: instance}
}

func flowRunResult(instance *FlowRuntimeInstance, steps int, suspended bool) FlowRunResult {
	history := append([]string(nil), instance.StateHistory...)
	return FlowRunResult{
		Result:       instance.Result,
		Completed:    instance.Completed,
		Suspended:    suspended && !instance.Completed,
		Steps:        steps,
		FinalState:   instance.CurrentState,
		StateHistory: history,
	}
}

func (i interpreter) checkCancelled() error {
	if i.ctx == nil {
		return nil
	}
	select {
	case <-i.ctx.Done():
		return i.ctx.Err()
	default:
		return nil
	}
}

func newInterpreter(program project.Program, stdout io.Writer) (interpreter, error) {
	if program.Profile == "Verilog" {
		return interpreter{}, fmt.Errorf("profile Verilog is compile-only; use oct build to emit SystemVerilog")
	}
	interp := interpreter{
		fftEngine:      fft.NewEngine(),
		program:        program,
		packageValues:  make(map[string]Value),
		functions:      make(map[string]ast.FunctionDecl),
		records:        make(map[string]ast.RecordDecl),
		enums:          make(map[string]ast.EnumDecl),
		refinements:    make(map[string]ast.ConceptDecl),
		flows:          make(map[string]ast.FlowDecl),
		functionSource: make(map[string]string),
		flowSource:     make(map[string]string),
		packageImports: make(map[string]map[string]struct{}),
		stdout:         stdout,
		workbooks:      newWrapperHandleStore[*xlsxWorkbook]("workbook"),
		images:         newWrapperHandleStore[*wrapperImage]("image"),
		pdfPages:       newWrapperHandleStore[*wrapperPDFPage]("pdf page"),
		uiMounts:       newWrapperHandleStore[*uiMount]("ui mount"),
		wrappers:       newWrapperBuiltinRegistry(xlsxWrapperBuiltins(), imageWrapperBuiltins(), plotWrapperBuiltins(), pdfWrapperBuiltins(), fileWrapperBuiltins(), pathWrapperBuiltins(), directoryWrapperBuiltins(), csvWrapperBuiltins(), artifactWrapperBuiltins(), archiveWrapperBuiltins(), compressionWrapperBuiltins(), hashWrapperBuiltins(), regexWrapperBuiltins(), timeWrapperBuiltins()),
		wrapperClients: newInterpretedWrapperClientCache(),
		staticProofs:   newStaticProofState(),
	}
	for currentPkg, pkg := range program.Packages {
		imports := make(map[string]struct{}, len(pkg.Imports))
		for _, imp := range pkg.Imports {
			imports[imp] = struct{}{}
		}
		interp.packageImports[currentPkg] = imports
		for _, record := range pkg.Records {
			interp.records[currentPkg+"."+record.Name] = record
		}
		for _, enumDecl := range pkg.Enums {
			interp.enums[currentPkg+"."+enumDecl.Name] = enumDecl
		}
		for _, conceptDecl := range pkg.Concepts {
			if len(conceptDecl.Requirements) > 0 {
				interp.refinements[currentPkg+"."+conceptDecl.Name] = conceptDecl
			}
		}
		for _, function := range pkg.Functions {
			key := currentPkg + "." + function.Name
			interp.functions[key] = function
			interp.functionSource[key] = currentPkg
		}
		for _, flow := range pkg.Flows {
			key := currentPkg + "." + flow.Name
			interp.flows[key] = flow
			interp.flowSource[key] = currentPkg
		}
	}
	for currentPkg, pkg := range program.Packages {
		for _, decl := range pkg.Lets {
			literal, ok := pkg.LetValues[decl.Name]
			if !ok {
				return interpreter{}, fmt.Errorf("package let %s.%s has not been type checked", currentPkg, decl.Name)
			}
			value, err := interp.evalExpr(newEnvironment(nil), currentPkg, literal)
			if err != nil {
				return interpreter{}, fmt.Errorf("materialize package let %s.%s: %w", currentPkg, decl.Name, err)
			}
			interp.packageValues[currentPkg+"."+decl.Name] = value.value
		}
	}
	index, err := buildInterpretedWrapperIndex(program)
	if err != nil {
		return interpreter{}, err
	}
	interp.wrapperIndex = index
	return interp, nil
}

func (i interpreter) close() {
	i.wrapperClients.close()
	i.fftEngine.Close()
}

func newEnvironment(parent *environment) *environment {
	return &environment{parent: parent, values: make(map[string]binding)}
}

func (e *environment) define(name string, value Value, mutable bool) {
	e.values[name] = binding{value: value, mutable: mutable}
}

// defineDeclared defines a mutable binding that was written with a type.
func (e *environment) defineDeclared(name string, value Value, declared *ast.TypeRef) {
	e.values[name] = binding{value: value, mutable: true, declared: declared}
}

func (e *environment) lookup(name string) (binding, bool) {
	for current := e; current != nil; current = current.parent {
		value, ok := current.values[name]
		if ok {
			return value, true
		}
	}
	return binding{}, false
}

func (e *environment) assign(name string, value Value) bool {
	for current := e; current != nil; current = current.parent {
		bindingValue, ok := current.values[name]
		if !ok {
			continue
		}
		if !bindingValue.mutable {
			return false
		}
		bindingValue.value = value
		current.values[name] = bindingValue
		return true
	}
	return false
}

func assignBindingValue(env *environment, name string, value Value) bool {
	for current := env; current != nil; current = current.parent {
		bindingValue, ok := current.values[name]
		if !ok {
			continue
		}
		bindingValue.value = value
		current.values[name] = bindingValue
		return true
	}
	return false
}

func snapshotEnvironment(env *environment) *environment {
	snapshot := newEnvironment(nil)
	chain := make([]*environment, 0)
	for current := env; current != nil; current = current.parent {
		chain = append(chain, current)
	}
	for idx := len(chain) - 1; idx >= 0; idx-- {
		for name, bindingValue := range chain[idx].values {
			snapshot.values[name] = binding{value: cloneValue(bindingValue.value), mutable: bindingValue.mutable}
		}
	}
	return snapshot
}

func snapshotEnvironmentBindings(env *environment, names []string) *environment {
	snapshot := newEnvironment(nil)
	for _, name := range names {
		if bindingValue, ok := env.lookup(name); ok {
			snapshot.values[name] = binding{value: cloneValue(bindingValue.value), mutable: bindingValue.mutable}
		}
	}
	return snapshot
}

func cloneValue(value Value) Value {
	copied := value
	switch value.Kind {
	case ValueArray:
		copied.Array = make([]Value, len(value.Array))
		for index := range value.Array {
			copied.Array[index] = cloneValue(value.Array[index])
		}
	case ValueVector:
		copied.Vector = make([]Value, len(value.Vector))
		for index := range value.Vector {
			copied.Vector[index] = cloneValue(value.Vector[index])
		}
	case ValueMatrix:
		copied.Matrix.Elements = make([]Value, len(value.Matrix.Elements))
		for index := range value.Matrix.Elements {
			copied.Matrix.Elements[index] = cloneValue(value.Matrix.Elements[index])
		}
	case ValueRecord:
		copied.Record.FieldOrder = append([]string(nil), value.Record.FieldOrder...)
		copied.Record.Fields = make(map[string]Value, len(value.Record.Fields))
		for key, fieldValue := range value.Record.Fields {
			copied.Record.Fields[key] = cloneValue(fieldValue)
		}
	case ValueEnum:
		if value.Enum.Payload != nil {
			payloadCopy := cloneValue(*value.Enum.Payload)
			copied.Enum.Payload = &payloadCopy
		}
	case ValueDiffOp:
		if value.DiffOp.Operand != nil {
			operandCopy := cloneValue(*value.DiffOp.Operand)
			copied.DiffOp.Operand = &operandCopy
		}
	case ValueFieldOp:
		if value.FieldOp.Left != nil {
			leftCopy := cloneValue(*value.FieldOp.Left)
			copied.FieldOp.Left = &leftCopy
		}
		if value.FieldOp.Right != nil {
			rightCopy := cloneValue(*value.FieldOp.Right)
			copied.FieldOp.Right = &rightCopy
		}
	}
	return copied
}

func (i interpreter) findMain(entryPackage string) (ast.FunctionDecl, error) {
	function, ok := i.functions[entryPackage+".Main"]
	if !ok {
		return ast.FunctionDecl{}, errors.New("missing Main function")
	}
	if len(function.Parameters) != 0 {
		return ast.FunctionDecl{}, errors.New("Main must not have parameters")
	}
	return function, nil
}

func (i interpreter) executeFunction(function ast.FunctionDecl, pkgName string, arguments []Value) (callResult, error) {
	i.inPrometheus = false
	if function.IsGoImport {
		return callResult{}, fmt.Errorf("OctGo import %s.%s is compiled-only; interpreted execution cannot call imported Go functions", pkgName, function.Name)
	}
	env := newEnvironment(nil)
	for index, parameter := range function.Parameters {
		env.define(parameter.Name, i.conform(arguments[index], parameter.Type, pkgName), false)
	}

	result, err := i.executeBlock(env, pkgName, function.Body)
	if err != nil {
		return callResult{}, err
	}
	if !result.returned {
		if function.ReturnType.Name == "Void" {
			return callResult{}, nil
		}
		return callResult{}, fmt.Errorf("runtime invariant violation: %s completed without returning", function.Name)
	}
	if function.IsFallible && result.value.Kind == ValueError {
		return callResult{hasError: true, errorVal: result.value}, nil
	}
	return callResult{value: i.conform(result.value, function.ReturnType, pkgName)}, nil
}

func (i interpreter) executeAnonymousFunction(function *AnonymousFunctionValue, arguments []Value) (callResult, error) {
	i.inPrometheus = false
	env := newEnvironment(nil)
	for _, capture := range function.Captures {
		env.define(capture.Name, cloneValue(capture.Value), false)
	}
	for index, parameter := range function.Expression.Parameters {
		env.define(parameter.Name, i.conform(arguments[index], parameter.Type, function.Package), false)
	}
	result, err := i.executeBlock(env, function.Package, function.Expression.Body)
	if err != nil {
		return callResult{}, err
	}
	if !result.returned {
		if function.Expression.ReturnType.Name == "Void" {
			return callResult{}, nil
		}
		return callResult{}, fmt.Errorf("runtime invariant violation: anonymous function completed without returning")
	}
	if function.Expression.IsFallible && result.value.Kind == ValueError {
		return callResult{hasError: true, errorVal: result.value}, nil
	}
	return callResult{value: i.conform(result.value, function.Expression.ReturnType, function.Package)}, nil
}

func (i interpreter) invokeFunctionValue(function FunctionValue, callerPackage string, arguments []Value) (callResult, error) {
	if function.Variant != nil {
		return callResult{value: buildVariant(function, arguments)}, nil
	}
	if function.Anonymous != nil {
		return i.executeAnonymousFunction(function.Anonymous, arguments)
	}
	declaration, ok := i.functions[function.Key]
	if !ok {
		return callResult{}, fmt.Errorf("runtime invariant violation: undefined function %s", function.Key)
	}
	targetPackage := callerPackage
	if dot := strings.Index(function.Key, "."); dot >= 0 {
		targetPackage = function.Key[:dot]
	}
	if targetPackage != callerPackage {
		for index := range arguments {
			arguments[index] = dequalifyTargetPackageValue(qualifyCrossPackageValue(cloneValue(arguments[index]), callerPackage), targetPackage)
		}
	}
	result, err := i.executeFunction(declaration, targetPackage, arguments)
	if err == nil && targetPackage != callerPackage {
		result.value = dequalifyTargetPackageValue(qualifyCrossPackageValue(result.value, targetPackage), callerPackage)
	}
	return result, err
}

func (i interpreter) instantiateFlow(flow ast.FlowDecl, pkgName string, arguments []Value) *FlowRuntimeInstance {
	rootEnv := newEnvironment(nil)
	for index, parameter := range flow.Parameters {
		rootEnv.define(parameter.Name, i.conform(arguments[index], parameter.Type, pkgName), false)
	}
	if len(flow.Board) > 0 {
		boardFields := make(map[string]Value, len(flow.Board))
		fieldOrder := make([]string, 0, len(flow.Board))
		for _, field := range flow.Board {
			boardFields[field.Name] = i.defaultFlowBoardValue(pkgName, field.Type)
			fieldOrder = append(fieldOrder, field.Name)
		}
		rootEnv.define("board", Value{
			Kind: ValueRecord,
			Record: RecordValue{
				TypeName:   "__flow_board_" + flow.Name,
				Fields:     boardFields,
				FieldOrder: fieldOrder,
			},
		}, false)
	}
	return &FlowRuntimeInstance{
		Decl:             flow,
		Package:          pkgName,
		RootEnv:          rootEnv,
		StateEnv:         nil,
		StateHistory:     nil,
		UtilityWhenSites: make(map[int]utilityWhenSiteState),
		DirtyBoardFields: make(map[string]struct{}),
	}
}

func (i interpreter) defaultFlowBoardValue(pkgName string, fieldType ast.TypeRef) Value {
	if fieldType.FlowInstanceOf != nil {
		return Value{Kind: ValueFlow}
	}
	if fieldType.IsArray || fieldType.ArrayDepth > 0 {
		return Value{Kind: ValueArray, Array: []Value{}}
	}
	if fieldType.VectorOf != nil {
		return Value{Kind: ValueVector, Vector: []Value{}}
	}
	if fieldType.MatrixOf != nil {
		return Value{Kind: ValueMatrix, Matrix: MatrixValue{Elements: []Value{}}}
	}
	switch fieldType.Name {
	case "Bool":
		return Value{Kind: ValueBool, Bool: false}
	case "Int":
		return Value{Kind: ValueInt, Int: 0}
	case "Float":
		return Value{Kind: ValueFloat, Float: 0.0}
	case "String":
		return Value{Kind: ValueString, Text: ""}
	default:
		if record, typeName, ok := i.lookupRecordDecl(pkgName, qualifiedTypeRefName(fieldType)); ok {
			fields := make(map[string]Value, len(record.Fields))
			order := make([]string, 0, len(record.Fields))
			for _, field := range record.Fields {
				fields[field.Name] = i.defaultFlowBoardValue(packageForTypeName(pkgName, typeName), field.Type)
				order = append(order, field.Name)
			}
			return Value{Kind: ValueRecord, Record: RecordValue{TypeName: typeName, Fields: fields, FieldOrder: order}}
		}
		if enum, typeName, ok := i.lookupEnumDeclOf(pkgName, fieldType); ok && len(enum.Variants) > 0 {
			variant := enum.Variants[0]
			value := EnumValue{TypeName: typeName, Variant: variant.Name}
			if variant.Payload != nil {
				payload := i.defaultFlowBoardValue(packageForTypeName(pkgName, typeName), *variant.Payload)
				value.Payload = &payload
			}
			return Value{Kind: ValueEnum, Enum: value}
		}
		return Value{}
	}
}

func qualifiedTypeRefName(ref ast.TypeRef) string {
	if ref.Package != "" {
		return ref.Package + "." + ref.Name
	}
	return ref.Name
}

func packageForTypeName(fallback string, typeName string) string {
	if pkg, _, ok := splitQualifiedTypeName(typeName); ok {
		return pkg
	}
	return fallback
}

type flowSignalKind int

const (
	flowSignalNone flowSignalKind = iota
	flowSignalSuspend
	flowSignalYield
	flowSignalGoto
	flowSignalReturn
)

type flowSignal struct {
	kind   flowSignalKind
	target string
	value  Value
}

const flowInstanceBindingName = "__oct_flow_instance"

func (i interpreter) stepFlow(instance *FlowRuntimeInstance, input *Value) error {
	if instance.Completed && input != nil {
		return fmt.Errorf("runtime error: input supplied after flow completion")
	}
	instance.HasYield = false
	if instance.Decl.TurnInput != nil {
		if input == nil {
			return fmt.Errorf("runtime invariant violation: input-bearing flow stepped without input")
		}
		instance.RootEnv.define(instance.Decl.TurnInput.Name, cloneValue(i.conform(*input, instance.Decl.TurnInput.Type, instance.Package)), false)
		defer delete(instance.RootEnv.values, instance.Decl.TurnInput.Name)
	}
	_, exhausted, _, err := i.stepFlowWithTransitionLimit(instance, 0)
	if exhausted {
		return fmt.Errorf("runtime invariant violation: unbounded Step exhausted an impossible transition limit")
	}
	return err
}

func (i interpreter) stepFlowWithTransitionLimit(instance *FlowRuntimeInstance, maxTransitions int) (int, bool, bool, error) {
	transitions := 0
	countTransition := func() bool {
		transitions++
		return maxTransitions > 0 && transitions > maxTransitions
	}
	if instance.Completed {
		return 0, false, false, nil
	}
	if instance.CurrentState == "" {
		instance.CurrentState = instance.Decl.EntryState
		instance.InstructionIndex = 0
		instance.StateEnv = newEnvironment(instance.RootEnv)
		instance.StateEnv.define(flowInstanceBindingName, Value{Kind: ValueFlow, Flow: instance}, false)
		instance.StateHistory = append(instance.StateHistory, instance.CurrentState)
		if countTransition() {
			return transitions, true, false, nil
		}
	}
	for {
		state, ok := findFlowState(instance.Decl, instance.CurrentState)
		if !ok {
			return transitions, false, false, fmt.Errorf("runtime invariant violation: unknown flow state %s", instance.CurrentState)
		}
		if instance.InstructionIndex >= len(state.Body.Statements) {
			return transitions, false, false, fmt.Errorf("runtime invariant violation: flow state %s exited without suspend or return", state.Name)
		}
		signal, err := i.executeFlowStmt(instance.StateEnv, instance.Package, state.Body.Statements[instance.InstructionIndex])
		if err != nil {
			return transitions, false, false, err
		}
		switch signal.kind {
		case flowSignalNone:
			instance.InstructionIndex++
		case flowSignalSuspend:
			instance.InstructionIndex++
			return transitions, false, true, nil
		case flowSignalYield:
			instance.InstructionIndex++
			instance.LastYield = cloneValue(signal.value)
			instance.HasYield = true
			return transitions, false, true, nil
		case flowSignalGoto:
			instance.CurrentState = signal.target
			instance.InstructionIndex = 0
			instance.StateEnv = newEnvironment(instance.RootEnv)
			instance.StateEnv.define(flowInstanceBindingName, Value{Kind: ValueFlow, Flow: instance}, false)
			instance.StateHistory = append(instance.StateHistory, instance.CurrentState)
			if countTransition() {
				return transitions, true, false, nil
			}
		case flowSignalReturn:
			instance.Completed = true
			instance.CurrentState = ""
			instance.Result = signal.value
			return transitions, false, false, nil
		}
	}
}

func findFlowState(flow ast.FlowDecl, name string) (ast.StateDecl, bool) {
	for _, state := range flow.States {
		if state.Name == name {
			return state, true
		}
	}
	return ast.StateDecl{}, false
}

func (i interpreter) executeBlock(parent *environment, pkgName string, block ast.Block) (stmtResult, error) {
	blockEnv := newEnvironment(parent)
	for _, statement := range block.Statements {
		if err := i.checkCancelled(); err != nil {
			return stmtResult{}, err
		}
		result, err := i.executeStmt(blockEnv, pkgName, statement)
		if err != nil {
			return stmtResult{}, err
		}
		if result.returned {
			return result, nil
		}
	}
	return stmtResult{}, nil
}

func (i interpreter) executeStmt(env *environment, pkgName string, stmt ast.Stmt) (stmtResult, error) {
	if err := i.checkCancelled(); err != nil {
		return stmtResult{}, err
	}
	switch node := stmt.(type) {
	case ast.LetStmt:
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}
		if node.TypeHint != nil {
			value.value = i.conform(value.value, *node.TypeHint, pkgName)
		}
		env.define(node.Name, cloneValue(value.value), false)
		return stmtResult{}, nil
	case ast.VarStmt:
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}
		if node.TypeHint != nil {
			env.defineDeclared(node.Name, cloneValue(i.conform(value.value, *node.TypeHint, pkgName)), node.TypeHint)
			return stmtResult{}, nil
		}
		env.define(node.Name, cloneValue(value.value), true)
		return stmtResult{}, nil
	case ast.DestructureAssignStmt:
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}
		if value.value.Kind != ValueTuple {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: destructuring assignment requires tuple value, got %s", valueTypeName(value.value))
		}
		if len(value.value.Tuple) != len(node.Names) {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: destructuring assignment expected %d elements, got %d", len(node.Names), len(value.value.Tuple))
		}
		for idx, name := range node.Names {
			if _, ok := env.lookup(name); !ok {
				env.define(name, value.value.Tuple[idx], false)
				continue
			}
			if !env.assign(name, i.conformAssigned(env, pkgName, name, value.value.Tuple[idx])) {
				return stmtResult{}, fmt.Errorf("runtime invariant violation: assignment target '%s' is not a mutable binding", name)
			}
		}
		return stmtResult{}, nil
	case ast.AssignStmt:
		if handled, result, err := i.executeSelfAppendAssignment(env, pkgName, node); handled {
			return result, err
		}
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}
		if !env.assign(node.Name, cloneValue(i.conformAssigned(env, pkgName, node.Name, value.value))) {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: assignment target '%s' is not a mutable binding", node.Name)
		}
		return stmtResult{}, nil
	case ast.IndexAssignStmt:
		targetBinding, ok := env.lookup(node.Target)
		if !ok {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: undefined variable %s", node.Target)
		}
		if !targetBinding.mutable {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: assignment target '%s' is not a mutable binding", node.Target)
		}
		if len(node.Indices) == 0 {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: index assignment requires at least one index")
		}
		indices := make([]int64, 0, len(node.Indices))
		for _, idxExpr := range node.Indices {
			index, err := i.evalExpr(env, pkgName, idxExpr)
			if err != nil {
				return stmtResult{}, err
			}
			if index.hasError {
				return stmtResult{value: index.errorVal, returned: true}, nil
			}
			if index.value.Kind != ValueInt || !index.value.Dimension.IsDimensionless() {
				return stmtResult{}, fmt.Errorf("runtime invariant violation: index must be Int, got %s", valueTypeName(index.value))
			}
			indices = append(indices, index.value.Int)
		}

		var value evalResult
		var err error
		if literal, fill := ast.EndsInFill(node.Value); fill {
			// `rows[i] = [value ...]`: the row being replaced fixes the
			// length of the new one.
			var extent int64
			if extent, err = filledRowExtent(targetBinding.value, indices); err != nil {
				return stmtResult{}, err
			}
			value, err = i.evalArrayLiteralWithExtent(env, pkgName, literal, extent)
		} else {
			value, err = i.evalExpr(env, pkgName, node.Value)
		}
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}

		updated := targetBinding.value
		value.value = conformIndexed(value.value, updated)
		switch updated.Kind {
		case ValueArray:
			var err error
			updated, err = assignNestedArrayIndex(updated, indices, value.value)
			if err != nil {
				return stmtResult{}, err
			}
		case ValueMatrix:
			if len(indices) != 2 {
				return stmtResult{}, fmt.Errorf("runtime invariant violation: matrix index assignment requires exactly 2 indices, got %d", len(indices))
			}
			r := indices[0]
			c := indices[1]
			if r < 0 || c < 0 || r >= int64(updated.Matrix.Rows) || c >= int64(updated.Matrix.Cols) {
				return stmtResult{}, fmt.Errorf("runtime error: index [%d, %d] out of bounds for matrix of shape %dx%d", r, c, updated.Matrix.Rows, updated.Matrix.Cols)
			}
			updated.Matrix.Elements[r*int64(updated.Matrix.Cols)+c] = value.value
		default:
			return stmtResult{}, fmt.Errorf("runtime invariant violation: index assignment requires array or matrix target")
		}
		if !env.assign(node.Target, updated) {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: assignment target '%s' is not a mutable binding", node.Target)
		}
		return stmtResult{}, nil
	case ast.FieldIndexAssignStmt:
		targetBinding, ok := env.lookup(node.Target)
		if !ok {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: undefined variable %s", node.Target)
		}
		if targetBinding.value.Kind != ValueRecord {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: field index assignment requires record target")
		}
		if len(node.Indices) == 0 {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: index assignment requires at least one index")
		}
		indices := make([]int64, 0, len(node.Indices))
		for _, idxExpr := range node.Indices {
			index, err := i.evalExpr(env, pkgName, idxExpr)
			if err != nil {
				return stmtResult{}, err
			}
			if index.hasError {
				return stmtResult{value: index.errorVal, returned: true}, nil
			}
			if index.value.Kind != ValueInt || !index.value.Dimension.IsDimensionless() {
				return stmtResult{}, fmt.Errorf("runtime invariant violation: index must be Int, got %s", valueTypeName(index.value))
			}
			indices = append(indices, index.value.Int)
		}
		updated := targetBinding.value
		fieldValue, exists := updated.Record.Fields[node.Field]
		if !exists {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: record type '%s' has no field '%s'", updated.Record.TypeName, node.Field)
		}
		var value evalResult
		var err error
		if literal, fill := ast.EndsInFill(node.Value); fill {
			// `board.rows[i] = [value ...]`: the row being replaced fixes
			// the length of the new one.
			var extent int64
			if extent, err = filledRowExtent(fieldValue, indices); err != nil {
				return stmtResult{}, err
			}
			value, err = i.evalArrayLiteralWithExtent(env, pkgName, literal, extent)
		} else {
			value, err = i.evalExpr(env, pkgName, node.Value)
		}
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}
		value.value = conformIndexed(value.value, fieldValue)
		switch fieldValue.Kind {
		case ValueArray:
			assigned, err := assignNestedArrayIndex(fieldValue, indices, value.value)
			if err != nil {
				return stmtResult{}, err
			}
			updated.Record.Fields[node.Field] = assigned
		case ValueMatrix:
			if len(indices) != 2 {
				return stmtResult{}, fmt.Errorf("runtime invariant violation: matrix index assignment requires exactly 2 indices, got %d", len(indices))
			}
			r := indices[0]
			c := indices[1]
			if r < 0 || c < 0 || r >= int64(fieldValue.Matrix.Rows) || c >= int64(fieldValue.Matrix.Cols) {
				return stmtResult{}, fmt.Errorf("runtime error: index [%d, %d] out of bounds for matrix of shape %dx%d", r, c, fieldValue.Matrix.Rows, fieldValue.Matrix.Cols)
			}
			fieldValue.Matrix.Elements[r*int64(fieldValue.Matrix.Cols)+c] = value.value
			updated.Record.Fields[node.Field] = fieldValue
		default:
			return stmtResult{}, fmt.Errorf("runtime invariant violation: index assignment requires array or matrix target")
		}
		_ = env.assign(node.Target, updated)
		return stmtResult{}, nil
	case ast.FieldAssignStmt:
		targetBinding, ok := env.lookup(node.Target)
		if !ok {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: undefined variable %s", node.Target)
		}
		if targetBinding.value.Kind != ValueRecord {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: field assignment requires record target")
		}
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}
		updated := targetBinding.value
		current, exists := updated.Record.Fields[node.Field]
		if !exists {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: record type '%s' has no field '%s'", updated.Record.TypeName, node.Field)
		}
		if declared := boardFieldType(env, node.Target, node.Field); declared != nil {
			value.value = i.conform(value.value, *declared, pkgName)
		} else {
			value.value = conformLike(value.value, current)
		}
		updated.Record.Fields[node.Field] = cloneValue(value.value)
		if !assignBindingValue(env, node.Target, updated) {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: undefined variable %s", node.Target)
		}
		if node.Target == "board" {
			if instance, flowErr := flowInstanceFromEnv(env); flowErr == nil {
				instance.DirtyBoardFields[node.Field] = struct{}{}
			}
		}
		return stmtResult{}, nil
	case ast.ReturnStmt:
		if node.Value == nil {
			return stmtResult{returned: true}, nil
		}
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}
		return stmtResult{value: value.value, returned: true}, nil
	case ast.PrometheusStmt:
		i.inPrometheus = true
		return i.executeBlock(env, pkgName, node.Body)
	case ast.ExprStmt:
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return stmtResult{}, err
		}
		if value.hasError {
			return stmtResult{value: value.errorVal, returned: true}, nil
		}
		return stmtResult{}, nil
	case ast.ForStmt:
		rangeValue, err := i.evalForLoopRange(env, pkgName, node)
		if err != nil {
			return stmtResult{}, err
		}
		if node.Direction == ast.ForDirectionDesc {
			for current := rangeValue.Start; current > rangeValue.End; current -= rangeValue.Step {
				if err := i.checkCancelled(); err != nil {
					return stmtResult{}, err
				}
				iterationEnv := newEnvironment(env)
				iterationEnv.define(node.Name, Value{Kind: ValueInt, Int: current}, false)
				result, err := i.executeBlock(iterationEnv, pkgName, node.Body)
				if err != nil {
					return stmtResult{}, err
				}
				if result.returned {
					return result, nil
				}
			}
			return stmtResult{}, nil
		}
		for current := rangeValue.Start; current < rangeValue.End; current += rangeValue.Step {
			if err := i.checkCancelled(); err != nil {
				return stmtResult{}, err
			}
			iterationEnv := newEnvironment(env)
			iterationEnv.define(node.Name, Value{Kind: ValueInt, Int: current}, false)
			result, err := i.executeBlock(iterationEnv, pkgName, node.Body)
			if err != nil {
				return stmtResult{}, err
			}
			if result.returned {
				return result, nil
			}
		}
		return stmtResult{}, nil
	case ast.MatchStmt:
		subject, err := i.evalExpr(env, pkgName, node.Subject)
		if err != nil {
			return stmtResult{}, err
		}
		armEnv := newEnvironment(env)
		if subject.hasError {
			armEnv.define(node.ErrName, subject.errorVal, false)
			return i.executeBlock(armEnv, pkgName, node.ErrBody)
		}
		armEnv.define(node.OkName, subject.value, false)
		return i.executeBlock(armEnv, pkgName, node.OkBody)
	case ast.IfStmt:
		condition, err := i.evalExpr(env, pkgName, node.Condition)
		if err != nil {
			return stmtResult{}, err
		}
		if condition.hasError {
			return stmtResult{value: condition.errorVal, returned: true}, nil
		}
		if condition.value.Kind != ValueBool {
			return stmtResult{}, fmt.Errorf("runtime invariant violation: if condition must be Bool, got %s", condition.value.Kind)
		}
		if condition.value.Bool {
			return i.executeBlock(env, pkgName, node.ThenBody)
		}
		if node.ElseBody != nil {
			return i.executeBlock(env, pkgName, *node.ElseBody)
		}
		return stmtResult{}, nil
	case ast.WhileStmt:
		for {
			if err := i.checkCancelled(); err != nil {
				return stmtResult{}, err
			}
			condition, err := i.evalExpr(env, pkgName, node.Condition)
			if err != nil {
				return stmtResult{}, err
			}
			if condition.hasError {
				return stmtResult{value: condition.errorVal, returned: true}, nil
			}
			if condition.value.Kind != ValueBool {
				return stmtResult{}, fmt.Errorf("runtime invariant violation: while condition must be Bool, got %s", condition.value.Kind)
			}
			if !condition.value.Bool {
				return stmtResult{}, nil
			}

			result, err := i.executeBlock(env, pkgName, node.Body)
			if err != nil {
				return stmtResult{}, err
			}
			if result.returned {
				return result, nil
			}
		}
	default:
		return stmtResult{}, fmt.Errorf("runtime invariant violation: unsupported statement %T", stmt)
	}
}

// executeSelfAppendAssignment preserves the immutable result semantics of
// xs = Append(xs, value) while avoiding two full-array clones per iteration.
// Other bindings receive deep copies at their binding boundary, so the mutable
// target owns this slice and may safely retain its capacity across iterations.
func (i interpreter) executeSelfAppendAssignment(env *environment, pkgName string, node ast.AssignStmt) (bool, stmtResult, error) {
	call, ok := node.Value.(ast.CallExpr)
	if !ok || len(call.TypeArguments) != 0 || len(call.Arguments) != 2 {
		return false, stmtResult{}, nil
	}
	callee, ok := call.Callee.(ast.IdentifierExpr)
	if !ok || callee.Name != "Append" {
		return false, stmtResult{}, nil
	}
	source, ok := call.Arguments[0].(ast.IdentifierExpr)
	if !ok || source.Name != node.Name {
		return false, stmtResult{}, nil
	}
	bindingValue, ok := env.lookup(node.Name)
	if !ok || !bindingValue.mutable || bindingValue.value.Kind != ValueArray {
		return false, stmtResult{}, nil
	}
	element, err := i.evalExpr(env, pkgName, call.Arguments[1])
	if err != nil {
		return true, stmtResult{}, err
	}
	if element.hasError {
		return true, stmtResult{value: element.errorVal, returned: true}, nil
	}
	if len(bindingValue.value.Array) > 0 && !sameValueType(bindingValue.value.Array[0], element.value) {
		return true, stmtResult{}, fmt.Errorf("runtime invariant violation: Append element type mismatch: expected %s, got %s", valueTypeName(bindingValue.value.Array[0]), valueTypeName(element.value))
	}
	bindingValue.value.Array = append(bindingValue.value.Array, cloneValue(element.value))
	if !env.assign(node.Name, bindingValue.value) {
		return true, stmtResult{}, fmt.Errorf("runtime invariant violation: assignment target '%s' is not a mutable binding", node.Name)
	}
	return true, stmtResult{}, nil
}

func assignNestedArrayIndex(target Value, indices []int64, value Value) (Value, error) {
	if len(indices) == 0 {
		return value, nil
	}
	if target.Kind != ValueArray {
		return Value{}, fmt.Errorf("runtime invariant violation: nested array index assignment requires array target")
	}
	index := indices[0]
	if index < 0 || index >= int64(len(target.Array)) {
		return Value{}, fmt.Errorf("runtime error: index %d out of bounds for array of length %d", index, len(target.Array))
	}
	// Targets are owned mutable bindings: declaration, assignment, capture,
	// board-write and snapshot boundaries detach their storage. Copy only the
	// incoming value, not the entire owned array on every indexed write.
	updated := target
	if len(indices) == 1 {
		destination := updated.Array[index]
		if destination.Kind == ValueArray && value.Kind == ValueArray && len(destination.Array) != len(value.Array) {
			return Value{}, fmt.Errorf("runtime error: row length mismatch: expected %d, got %d", len(destination.Array), len(value.Array))
		}
		updated.Array[index] = cloneValue(value)
		return updated, nil
	}
	child, err := assignNestedArrayIndex(updated.Array[index], indices[1:], value)
	if err != nil {
		return Value{}, err
	}
	updated.Array[index] = child
	return updated, nil
}

func (i interpreter) executeFlowBlock(parent *environment, pkgName string, block ast.Block) (flowSignal, error) {
	blockEnv := newEnvironment(parent)
	for _, statement := range block.Statements {
		signal, err := i.executeFlowStmt(blockEnv, pkgName, statement)
		if err != nil {
			return flowSignal{}, err
		}
		if signal.kind != flowSignalNone {
			return signal, nil
		}
	}
	return flowSignal{}, nil
}

func (i interpreter) executeFlowStmt(env *environment, pkgName string, stmt ast.Stmt) (flowSignal, error) {
	switch node := stmt.(type) {
	case ast.GotoStmt:
		return flowSignal{kind: flowSignalGoto, target: node.Target}, nil
	case ast.SuspendStmt:
		return flowSignal{kind: flowSignalSuspend}, nil
	case ast.YieldStmt:
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return flowSignal{}, err
		}
		if value.hasError {
			return flowSignal{}, fmt.Errorf("runtime invariant violation: yield expression was fallible")
		}
		if instance, flowErr := flowInstanceFromEnv(env); flowErr == nil && instance.Decl.YieldType != nil {
			value.value = i.conform(value.value, *instance.Decl.YieldType, pkgName)
		}
		return flowSignal{kind: flowSignalYield, value: value.value}, nil
	case ast.RememberStmt:
		instance, err := flowInstanceFromEnv(env)
		if err != nil {
			return flowSignal{}, err
		}
		instance.HasResumeTarget = true
		instance.ResumeTarget = instance.CurrentState
		return flowSignal{}, nil
	case ast.ResumeStmt:
		instance, err := flowInstanceFromEnv(env)
		if err != nil {
			return flowSignal{}, err
		}
		if !instance.HasResumeTarget {
			return flowSignal{}, fmt.Errorf("runtime error: resume called with empty resume slot")
		}
		target := instance.ResumeTarget
		instance.HasResumeTarget = false
		instance.ResumeTarget = ""
		return flowSignal{kind: flowSignalGoto, target: target}, nil
	case ast.ReturnStmt:
		if node.Value == nil {
			return flowSignal{kind: flowSignalReturn}, nil
		}
		value, err := i.evalExpr(env, pkgName, node.Value)
		if err != nil {
			return flowSignal{}, err
		}
		if value.hasError {
			return flowSignal{kind: flowSignalReturn, value: value.errorVal}, nil
		}
		if instance, flowErr := flowInstanceFromEnv(env); flowErr == nil {
			value.value = i.conform(value.value, instance.Decl.ReturnType, pkgName)
		}
		return flowSignal{kind: flowSignalReturn, value: value.value}, nil
	case ast.IfStmt:
		condition, err := i.evalExpr(env, pkgName, node.Condition)
		if err != nil {
			return flowSignal{}, err
		}
		if condition.hasError {
			return flowSignal{kind: flowSignalReturn, value: condition.errorVal}, nil
		}
		if condition.value.Kind != ValueBool {
			return flowSignal{}, fmt.Errorf("runtime invariant violation: if condition must be Bool, got %s", condition.value.Kind)
		}
		if condition.value.Bool {
			return i.executeFlowBlock(env, pkgName, node.ThenBody)
		}
		if node.ElseBody != nil {
			return i.executeFlowBlock(env, pkgName, *node.ElseBody)
		}
		return flowSignal{}, nil
	case ast.WhileStmt:
		for {
			condition, err := i.evalExpr(env, pkgName, node.Condition)
			if err != nil {
				return flowSignal{}, err
			}
			if condition.hasError {
				return flowSignal{kind: flowSignalReturn, value: condition.errorVal}, nil
			}
			if condition.value.Kind != ValueBool {
				return flowSignal{}, fmt.Errorf("runtime invariant violation: while condition must be Bool, got %s", condition.value.Kind)
			}
			if !condition.value.Bool {
				return flowSignal{}, nil
			}
			signal, err := i.executeFlowBlock(env, pkgName, node.Body)
			if err != nil {
				return flowSignal{}, err
			}
			if signal.kind != flowSignalNone {
				return signal, nil
			}
		}
	case ast.ForStmt:
		rangeValue, err := i.evalForLoopRange(env, pkgName, node)
		if err != nil {
			return flowSignal{}, err
		}
		if node.Direction == ast.ForDirectionDesc {
			for current := rangeValue.Start; current > rangeValue.End; current -= rangeValue.Step {
				iterationEnv := newEnvironment(env)
				iterationEnv.define(node.Name, Value{Kind: ValueInt, Int: current}, false)
				signal, err := i.executeFlowBlock(iterationEnv, pkgName, node.Body)
				if err != nil {
					return flowSignal{}, err
				}
				if signal.kind != flowSignalNone {
					return signal, nil
				}
			}
			return flowSignal{}, nil
		}
		for current := rangeValue.Start; current < rangeValue.End; current += rangeValue.Step {
			iterationEnv := newEnvironment(env)
			iterationEnv.define(node.Name, Value{Kind: ValueInt, Int: current}, false)
			signal, err := i.executeFlowBlock(iterationEnv, pkgName, node.Body)
			if err != nil {
				return flowSignal{}, err
			}
			if signal.kind != flowSignalNone {
				return signal, nil
			}
		}
		return flowSignal{}, nil
	case ast.MatchStmt:
		subject, err := i.evalExpr(env, pkgName, node.Subject)
		if err != nil {
			return flowSignal{}, err
		}
		armEnv := newEnvironment(env)
		if subject.hasError {
			armEnv.define(node.ErrName, subject.errorVal, false)
			return i.executeFlowBlock(armEnv, pkgName, node.ErrBody)
		}
		armEnv.define(node.OkName, subject.value, false)
		return i.executeFlowBlock(armEnv, pkgName, node.OkBody)
	case ast.WhenStmt:
		for _, whenCase := range node.Cases {
			condition, err := i.evalExpr(env, pkgName, whenCase.Condition)
			if err != nil {
				return flowSignal{}, err
			}
			if condition.hasError {
				return flowSignal{kind: flowSignalReturn, value: condition.errorVal}, nil
			}
			if condition.value.Kind != ValueBool {
				return flowSignal{}, fmt.Errorf("runtime invariant violation: when case condition must be Bool, got %s", condition.value.Kind)
			}
			if condition.value.Bool {
				return i.executeWhenAction(env, pkgName, whenCase.Action)
			}
		}
		return i.executeWhenAction(env, pkgName, node.Else)
	default:
		result, err := i.executeStmt(env, pkgName, stmt)
		if err != nil {
			return flowSignal{}, err
		}
		if result.returned {
			return flowSignal{kind: flowSignalReturn, value: result.value}, nil
		}
		return flowSignal{}, nil
	}
}

func flowInstanceFromEnv(env *environment) (*FlowRuntimeInstance, error) {
	bindingValue, ok := env.lookup(flowInstanceBindingName)
	if !ok {
		return nil, fmt.Errorf("runtime invariant violation: flow instance binding is missing")
	}
	if bindingValue.value.Kind != ValueFlow || bindingValue.value.Flow == nil {
		return nil, fmt.Errorf("runtime invariant violation: flow instance binding is invalid")
	}
	return bindingValue.value.Flow, nil
}

func (i interpreter) executeWhenAction(env *environment, pkgName string, action ast.WhenAction) (flowSignal, error) {
	switch node := action.(type) {
	case ast.WhenGotoAction:
		return flowSignal{kind: flowSignalGoto, target: node.Target}, nil
	case ast.WhenSuspendAction:
		return flowSignal{kind: flowSignalSuspend}, nil
	case ast.WhenReturnAction:
		return i.executeFlowStmt(env, pkgName, ast.ReturnStmt{Value: node.Value})
	case ast.WhenBlockAction:
		for _, statement := range node.Statements {
			signal, err := i.executeFlowStmt(env, pkgName, statement)
			if err != nil {
				return flowSignal{}, err
			}
			if signal.kind != flowSignalNone {
				return signal, nil
			}
		}
		return flowSignal{}, nil
	default:
		return flowSignal{}, fmt.Errorf("runtime invariant violation: unsupported when action %T", action)
	}
}

func (i interpreter) evalExpr(env *environment, pkgName string, expr ast.Expr) (evalResult, error) {
	switch node := expr.(type) {
	case ast.IntegerLiteral:
		value, err := strconv.ParseInt(node.Value, 10, 64)
		if err != nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: invalid integer literal %q: %w", node.Value, err)
		}
		return evalResult{value: Value{Kind: ValueInt, Int: value, Dimension: node.Dimension}}, nil
	case ast.FloatLiteral:
		value, err := strconv.ParseFloat(node.Value, 64)
		if err != nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: invalid float literal %q: %w", node.Value, err)
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: value, Dimension: node.Dimension}}, nil
	case ast.BoolLiteral:
		return evalResult{value: Value{Kind: ValueBool, Bool: node.Value}}, nil
	case ast.StringLiteralExpr:
		return evalResult{value: Value{Kind: ValueString, Text: node.Value}}, nil
	case ast.ArrayLiteralExpr:
		return i.evalArrayLiteralExpr(env, pkgName, node)
	case ast.RepeatExpr:
		return evalResult{}, fmt.Errorf("runtime invariant violation: `...` reached the interpreter outside an array literal")
	case ast.VectorLiteralExpr:
		return i.evalVectorLiteralExpr(env, pkgName, node)
	case ast.MatrixLiteralExpr:
		return i.evalMatrixLiteralExpr(env, pkgName, node)
	case ast.IdentifierExpr:
		valueBinding, ok := env.lookup(node.Name)
		if ok {
			return evalResult{value: valueBinding.value}, nil
		}
		functionKey := pkgName + "." + node.Name
		if value, exists := i.packageValues[functionKey]; exists {
			return evalResult{value: value}, nil
		}
		if _, exists := i.functions[functionKey]; exists {
			return evalResult{value: Value{Kind: ValueFunc, Function: FunctionValue{Key: functionKey}}}, nil
		}
		return evalResult{}, fmt.Errorf("runtime invariant violation: undefined variable %s", node.Name)
	case ast.FunctionExpr:
		captures := make([]CapturedValue, 0, len(node.Captures))
		for _, capture := range node.Captures {
			value, err := i.evalExpr(env, pkgName, capture.Value)
			if err != nil {
				return evalResult{}, err
			}
			if value.hasError {
				return evalResult{hasError: true, errorVal: value.errorVal}, nil
			}
			captures = append(captures, CapturedValue{Name: capture.Name, Value: cloneValue(value.value)})
		}
		return evalResult{value: Value{Kind: ValueFunc, Function: FunctionValue{Anonymous: &AnonymousFunctionValue{Expression: node, Package: pkgName, Captures: captures}}}}, nil
	case ast.CallExpr:
		return i.evalCallExpr(env, pkgName, node)
	case ast.RecordLiteralExpr:
		return i.evalRecordLiteralExpr(env, pkgName, node)
	case ast.RecordUpdateExpr:
		return i.evalRecordUpdateExpr(env, pkgName, node)
	case ast.EnumValueExpr:
		enumDecl, enumTypeName, ok := i.lookupEnumDecl(pkgName, node.EnumName)
		if !ok {
			return evalResult{}, fmt.Errorf("runtime invariant violation: unknown enum type %s", node.EnumName)
		}
		variant, found := lookupEnumVariant(enumDecl, node.Variant)
		if !found {
			return evalResult{}, fmt.Errorf("runtime invariant violation: enum '%s' has no variant '%s'", node.EnumName, node.Variant)
		}
		if variant.Payload != nil {
			return evalResult{value: variantFunction(enumTypeName, node.Variant)}, nil
		}
		return evalResult{value: Value{Kind: ValueEnum, Enum: EnumValue{TypeName: enumTypeName, Variant: node.Variant}}}, nil
	case ast.IndexExpr:
		target, err := i.evalExpr(env, pkgName, node.Target)
		if err != nil {
			return evalResult{}, err
		}
		if target.hasError {
			return evalResult{hasError: true, errorVal: target.errorVal}, nil
		}
		indices := make([]int64, 0, len(node.Indices))
		indexLabels := make([]string, 0, len(node.Indices))
		allIntIndices := true
		allIndexIndices := true
		for _, idxExpr := range node.Indices {
			index, err := i.evalExpr(env, pkgName, idxExpr)
			if err != nil {
				return evalResult{}, err
			}
			if index.hasError {
				return evalResult{hasError: true, errorVal: index.errorVal}, nil
			}
			if index.value.Kind == ValueInt && index.value.Dimension.IsDimensionless() {
				indices = append(indices, index.value.Int)
				allIndexIndices = false
				continue
			}
			if index.value.Kind == ValueIndex {
				indexLabels = append(indexLabels, index.value.Text)
				allIntIndices = false
				continue
			}
			return evalResult{}, fmt.Errorf("runtime invariant violation: index must be Int or Index, got %s", valueTypeName(index.value))
		}
		switch target.value.Kind {
		case ValueArray:
			if !allIntIndices {
				return evalResult{}, fmt.Errorf("runtime invariant violation: array indexing requires Int index")
			}
			if len(indices) != 1 {
				return evalResult{}, fmt.Errorf("runtime invariant violation: array indexing requires exactly 1 index, got %d", len(indices))
			}
			if indices[0] < 0 || indices[0] >= int64(len(target.value.Array)) {
				return evalResult{}, fmt.Errorf("runtime error: index %d out of bounds for array of length %d", indices[0], len(target.value.Array))
			}
			return evalResult{value: target.value.Array[indices[0]]}, nil
		case ValueBytes:
			if !allIntIndices {
				return evalResult{}, fmt.Errorf("runtime invariant violation: bytes indexing requires Int index")
			}
			if len(indices) != 1 {
				return evalResult{}, fmt.Errorf("runtime invariant violation: bytes indexing requires exactly 1 index, got %d", len(indices))
			}
			if indices[0] < 0 || indices[0] >= int64(len(target.value.Bytes)) {
				return evalResult{}, fmt.Errorf("runtime error: index %d out of bounds for bytes of length %d", indices[0], len(target.value.Bytes))
			}
			return evalResult{value: Value{Kind: ValueInt, Int: int64(target.value.Bytes[indices[0]])}}, nil
		case ValueVector:
			if allIndexIndices {
				if len(indexLabels) != 1 {
					return evalResult{}, fmt.Errorf("runtime invariant violation: vector Einstein term access requires exactly 1 index, got %d", len(indexLabels))
				}
				if strings.TrimSpace(indexLabels[0]) == "" {
					return evalResult{}, fmt.Errorf("runtime error: Einstein indices must be non-empty")
				}
				return evalResult{einTerm: &einsteinIndexedTerm{value: target.value, labels: indexLabels, rank: 1}}, nil
			}
			if !allIntIndices {
				return evalResult{}, fmt.Errorf("runtime invariant violation: vector indexing expects either [Int] element access or [Index] Einstein term access")
			}
			if len(indices) != 1 {
				return evalResult{}, fmt.Errorf("runtime invariant violation: vector indexing requires exactly 1 index, got %d", len(indices))
			}
			if indices[0] < 0 || indices[0] >= int64(len(target.value.Vector)) {
				return evalResult{}, fmt.Errorf("runtime error: index %d out of bounds for vector of length %d", indices[0], len(target.value.Vector))
			}
			return evalResult{value: target.value.Vector[indices[0]]}, nil
		case ValueMatrix:
			if allIndexIndices {
				if len(indexLabels) != 2 {
					return evalResult{}, fmt.Errorf("runtime invariant violation: matrix Einstein term access requires exactly 2 indices, got %d", len(indexLabels))
				}
				if strings.TrimSpace(indexLabels[0]) == "" || strings.TrimSpace(indexLabels[1]) == "" {
					return evalResult{}, fmt.Errorf("runtime error: Einstein indices must be non-empty")
				}
				if indexLabels[0] == indexLabels[1] {
					return evalResult{}, fmt.Errorf("runtime error: trace-style contraction '[%s,%s]' is not supported in M3; use Trace(...) for now", indexLabels[0], indexLabels[1])
				}
				return evalResult{einTerm: &einsteinIndexedTerm{value: target.value, labels: indexLabels, rank: 2}}, nil
			}
			if !allIntIndices {
				return evalResult{}, fmt.Errorf("runtime invariant violation: matrix indexing requires either Int,Int element access or Index,Index Einstein term access")
			}
			if len(indices) != 2 {
				return evalResult{}, fmt.Errorf("runtime invariant violation: matrix indexing requires exactly 2 indices, got %d", len(indices))
			}
			r, c := indices[0], indices[1]
			if r < 0 || r >= int64(target.value.Matrix.Rows) || c < 0 || c >= int64(target.value.Matrix.Cols) {
				return evalResult{}, fmt.Errorf("runtime error: index [%d, %d] out of bounds for matrix of shape %dx%d", r, c, target.value.Matrix.Rows, target.value.Matrix.Cols)
			}
			return evalResult{value: target.value.Matrix.Elements[int(r)*target.value.Matrix.Cols+int(c)]}, nil
		case ValueDiffOp, ValueFieldOp:
			if !allIntIndices {
				return evalResult{}, fmt.Errorf("runtime invariant violation: representational field expression indexing requires Int indices")
			}
			if len(indices) == 0 || len(indices) > 2 {
				return evalResult{}, fmt.Errorf("runtime invariant violation: representational field expression indexing requires 1 or 2 indices, got %d", len(indices))
			}
			projected, err := buildFieldProjection(target.value, indices)
			if err != nil {
				return evalResult{}, err
			}
			return evalResult{value: projected}, nil
		case ValueRecord:
			tableDecl, _, ok := i.lookupRecordDecl(pkgName, target.value.Record.TypeName)
			if !ok || !tableDecl.IsTable {
				return evalResult{}, fmt.Errorf("runtime invariant violation: cannot index non-table record %s", target.value.Record.TypeName)
			}
			if !allIntIndices || len(indices) != 1 {
				return evalResult{}, fmt.Errorf("runtime invariant violation: record table indexing requires exactly one Int index")
			}
			rowIndex := indices[0]
			rowFields := make(map[string]Value, len(tableDecl.Fields))
			rowOrder := make([]string, 0, len(tableDecl.Fields))
			for _, field := range tableDecl.Fields {
				column := target.value.Record.Fields[field.Name]
				if rowIndex < 0 || rowIndex >= int64(len(column.Array)) {
					return evalResult{}, fmt.Errorf("runtime error [OCT-RTBL005]: row index %d out of bounds for record table '%s' of length %d", rowIndex, target.value.Record.TypeName, len(column.Array))
				}
				rowFields[field.Name] = column.Array[rowIndex]
				rowOrder = append(rowOrder, field.Name)
			}
			return evalResult{value: Value{Kind: ValueRecord, Record: RecordValue{
				TypeName: "__oct_table_row_" + target.value.Record.TypeName, FieldOrder: rowOrder, Fields: rowFields,
				StaticSubject: target.value.Record.StaticSubject, StaticRow: int(rowIndex), HasStaticRow: target.value.Record.StaticSubject.Identity != "",
				StaticExtent: len(target.value.Record.Fields[tableDecl.Fields[0].Name].Array),
			}}}, nil
		default:
			return evalResult{}, fmt.Errorf("runtime invariant violation: cannot index value of kind %s", target.value.Kind)
		}
	case ast.FieldAccessExpr:
		if pkgIdentifier, ok := node.Target.(ast.IdentifierExpr); ok {
			functionKey := pkgIdentifier.Name + "." + node.Field
			if _, exists := i.functions[functionKey]; exists {
				return evalResult{value: Value{Kind: ValueFunc, Function: FunctionValue{Key: functionKey}}}, nil
			}
		}
		if identifier, ok := node.Target.(ast.IdentifierExpr); ok {
			if enumDecl, enumTypeName, enumExists := i.lookupEnumDecl(pkgName, identifier.Name); enumExists {
				variant, exists := lookupEnumVariant(enumDecl, node.Field)
				if exists {
					if variant.Payload != nil {
						return evalResult{value: variantFunction(enumTypeName, node.Field)}, nil
					}
					return evalResult{value: Value{Kind: ValueEnum, Enum: EnumValue{TypeName: enumTypeName, Variant: node.Field}}}, nil
				}
				return evalResult{}, fmt.Errorf("runtime invariant violation: enum '%s' has no variant '%s'", identifier.Name, node.Field)
			}
		}
		if enumName, ok := flattenQualifiedEnumTarget(node.Target); ok {
			if enumDecl, enumTypeName, enumExists := i.lookupEnumDecl(pkgName, enumName); enumExists {
				variant, exists := lookupEnumVariant(enumDecl, node.Field)
				if exists {
					if variant.Payload != nil {
						return evalResult{value: variantFunction(enumTypeName, node.Field)}, nil
					}
					return evalResult{value: Value{Kind: ValueEnum, Enum: EnumValue{TypeName: enumTypeName, Variant: node.Field}}}, nil
				}
				return evalResult{}, fmt.Errorf("runtime invariant violation: enum '%s' has no variant '%s'", enumName, node.Field)
			}
		}
		target, err := i.evalExpr(env, pkgName, node.Target)
		if err != nil {
			return evalResult{}, err
		}
		if target.hasError {
			return evalResult{hasError: true, errorVal: target.errorVal}, nil
		}
		if target.value.Kind == ValueMatrix {
			switch node.Field {
			case "rows":
				return evalResult{value: Value{Kind: ValueInt, Int: int64(target.value.Matrix.Rows)}}, nil
			case "cols":
				return evalResult{value: Value{Kind: ValueInt, Int: int64(target.value.Matrix.Cols)}}, nil
			default:
				return evalResult{}, fmt.Errorf("runtime invariant violation: type 'Matrix' has no field '%s'", node.Field)
			}
		}
		if target.value.Kind != ValueRecord {
			return evalResult{}, fmt.Errorf("runtime invariant violation: field access requires record value, got %s", valueTypeName(target.value))
		}
		fieldValue, ok := target.value.Record.Fields[node.Field]
		if !ok {
			return evalResult{}, fmt.Errorf("runtime invariant violation: type '%s' has no field '%s'", target.value.Record.TypeName, node.Field)
		}
		if target.value.Record.HasStaticRow {
			for ordinal, fieldName := range target.value.Record.FieldOrder {
				if fieldName == node.Field {
					origin := staticFieldOrigin{
						Field: layoutcontract.FieldRef{Subject: target.value.Record.StaticSubject, Ordinal: ordinal, Name: node.Field},
						Row:   target.value.Record.StaticRow, Extent: target.value.Record.StaticExtent,
					}
					fieldValue.StaticField = &origin
					break
				}
			}
		}
		return evalResult{value: fieldValue}, nil
	case ast.ParenExpr:
		return i.evalExpr(env, pkgName, node.Inner)
	case ast.BinaryExpr:
		left, err := i.evalExpr(env, pkgName, node.Left)
		if err != nil {
			return evalResult{}, err
		}
		if left.hasError {
			return evalResult{hasError: true, errorVal: left.errorVal}, nil
		}
		if node.Operator == "and" {
			if left.value.Kind != ValueBool {
				return evalResult{}, fmt.Errorf("runtime invariant violation: operator 'and' requires Bool operands")
			}
			if !left.value.Bool {
				return evalResult{value: Value{Kind: ValueBool, Bool: false}}, nil
			}
		}
		if node.Operator == "or" {
			if left.value.Kind != ValueBool {
				return evalResult{}, fmt.Errorf("runtime invariant violation: operator 'or' requires Bool operands")
			}
			if left.value.Bool {
				return evalResult{value: Value{Kind: ValueBool, Bool: true}}, nil
			}
		}
		right, err := i.evalExpr(env, pkgName, node.Right)
		if err != nil {
			return evalResult{}, err
		}
		if right.hasError {
			return evalResult{hasError: true, errorVal: right.errorVal}, nil
		}
		if left.einTerm != nil || right.einTerm != nil {
			result, labels, err := evalEinsteinIndexedBinaryExpr(node.Operator, left, right)
			if err != nil {
				return evalResult{}, err
			}
			return evalResult{
				value:   result,
				einTerm: einsteinTermForValue(result, labels),
			}, nil
		}
		var value Value
		if i.inPrometheus && node.Operator == "@" && left.value.Kind == ValueMatrix && right.value.Kind == ValueMatrix {
			value, err = strictPrometheusMatMul(left.value, right.value)
		} else {
			value, err = evalBinaryExpr(node.Operator, left.value, right.value)
		}
		if err != nil {
			return evalResult{}, err
		}
		i.staticProofs.observe(node.Operator, left.value, right.value, value)
		return evalResult{value: value}, nil
	case ast.UnaryExpr:
		operand, err := i.evalExpr(env, pkgName, node.Operand)
		if err != nil {
			return evalResult{}, err
		}
		if operand.hasError {
			return evalResult{hasError: true, errorVal: operand.errorVal}, nil
		}
		switch node.Operator {
		case "not":
			if operand.value.Kind != ValueBool {
				return evalResult{}, fmt.Errorf("runtime invariant violation: operator 'not' requires Bool operand")
			}
			return evalResult{value: Value{Kind: ValueBool, Bool: !operand.value.Bool}}, nil
		case "-":
			switch operand.value.Kind {
			case ValueInt:
				return evalResult{value: Value{Kind: ValueInt, Int: -operand.value.Int, Dimension: operand.value.Dimension}}, nil
			case ValueFloat:
				return evalResult{value: Value{Kind: ValueFloat, Float: -operand.value.Float, Dimension: operand.value.Dimension}}, nil
			default:
				return evalResult{}, fmt.Errorf("runtime invariant violation: operator '-' requires Int or Float operand")
			}
		default:
			return evalResult{}, fmt.Errorf("runtime invariant violation: unsupported unary operator %q", node.Operator)
		}
	case ast.RangeExpr:
		value, err := i.evalRangeExpr(env, pkgName, node)
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: value}, nil
	case ast.PropagateExpr:
		inner, err := i.evalExpr(env, pkgName, node.Inner)
		if err != nil {
			return evalResult{}, err
		}
		if inner.hasError {
			return inner, nil
		}
		return evalResult{value: inner.value}, nil
	case ast.UnwrapExpr:
		inner, err := i.evalExpr(env, pkgName, node.Inner)
		if err != nil {
			return evalResult{}, err
		}
		if inner.hasError {
			return evalResult{}, fmt.Errorf("fatal error: %s", inner.errorVal.Error.Message)
		}
		return evalResult{value: inner.value}, nil
	case ast.SwitchExpr:
		return i.evalSwitchExpr(env, pkgName, node)
	case ast.MatchExpr:
		return i.evalMatchExpr(env, pkgName, node)
	case ast.IfExpr:
		return i.evalIfExpr(env, pkgName, node)
	case ast.UtilityWhenExpr:
		return i.evalUtilityWhenExpr(env, pkgName, node)
	case ast.BatchExpr:
		return i.evalBatchExpr(env, pkgName, node)
	default:
		return evalResult{}, fmt.Errorf("runtime invariant violation: unsupported expression %T", expr)
	}
}

func (i interpreter) evalBatchExpr(env *environment, pkgName string, expr ast.BatchExpr) (evalResult, error) {
	input, err := i.evalExpr(env, pkgName, expr.Input)
	if err != nil {
		return evalResult{}, err
	}
	if input.hasError {
		return evalResult{hasError: true, errorVal: input.errorVal}, nil
	}
	if input.value.Kind != ValueArray {
		return evalResult{}, fmt.Errorf("runtime invariant violation: batch input must be array, got %s", input.value.Kind)
	}

	items := input.value.Array
	if len(items) == 0 {
		return evalResult{value: Value{Kind: ValueArray, Array: []Value{}}}, nil
	}

	type batchFailure struct {
		index    int
		failed   bool
		hasError bool
		errorVal Value
		err      error
	}

	const batchDepthBinding = "\x00oct.internal.batch.depth"
	depth := int64(0)
	if bindingValue, ok := env.lookup(batchDepthBinding); ok && bindingValue.value.Kind == ValueInt {
		depth = bindingValue.value.Int
	}
	plan := batchplan.Make(len(items), depth == 0)
	captureNames := batchcapture.Names(expr.Body, expr.ItemName)
	output := make([]Value, len(items))
	failures := make([]batchFailure, plan.WorkerCount)
	processRange := func(slot, start, end int) {
		failure := batchFailure{index: end}
		for index := start; index < end; index++ {
			itemEnv := snapshotEnvironmentBindings(env, captureNames)
			itemEnv.define(batchDepthBinding, Value{Kind: ValueInt, Int: depth + 1}, false)
			itemEnv.define(expr.ItemName, items[index], false)
			outcome, execErr := i.executeBlock(itemEnv, pkgName, expr.Body)
			if execErr != nil {
				if !failure.failed {
					failure = batchFailure{index: index, failed: true, err: execErr}
				}
				continue
			}
			if !outcome.returned {
				if !failure.failed {
					failure = batchFailure{index: index, failed: true, err: fmt.Errorf("runtime invariant violation: batch body must return exactly one value per item")}
				}
				continue
			}
			if outcome.value.Kind == ValueError {
				if !failure.failed {
					failure = batchFailure{index: index, failed: true, hasError: true, errorVal: outcome.value}
				}
				continue
			}
			output[index] = cloneValue(outcome.value)
		}
		failures[slot] = failure
	}
	if plan.Strategy == batchplan.Sequential {
		processRange(0, 0, len(items))
	} else {
		var wg sync.WaitGroup
		for slot := 0; slot < plan.WorkerCount; slot++ {
			start := slot * plan.ChunkSize
			end := min(start+plan.ChunkSize, len(items))
			if start >= end {
				continue
			}
			wg.Add(1)
			go func(slot, start, end int) {
				defer wg.Done()
				processRange(slot, start, end)
			}(slot, start, end)
		}
		wg.Wait()
	}
	failedIndex := len(items)
	var selected batchFailure
	for _, failure := range failures {
		if failure.failed && failure.index < failedIndex {
			failedIndex = failure.index
			selected = failure
		}
	}
	if selected.err != nil {
		return evalResult{}, selected.err
	}
	if selected.hasError {
		return evalResult{hasError: true, errorVal: selected.errorVal}, nil
	}
	return evalResult{value: Value{Kind: ValueArray, Array: output}}, nil
}

func (i interpreter) evalIfExpr(env *environment, pkgName string, expr ast.IfExpr) (evalResult, error) {
	condition, err := i.evalExpr(env, pkgName, expr.Condition)
	if err != nil {
		return evalResult{}, err
	}
	if condition.hasError {
		return evalResult{hasError: true, errorVal: condition.errorVal}, nil
	}
	if condition.value.Kind != ValueBool {
		return evalResult{}, fmt.Errorf("runtime invariant violation: if expression condition must be Bool, got %s", condition.value.Kind)
	}
	if condition.value.Bool {
		return i.evalExpr(env, pkgName, expr.ThenExpr)
	}
	return i.evalExpr(env, pkgName, expr.ElseExpr)
}

func (i interpreter) evalUtilityWhenExpr(env *environment, pkgName string, expr ast.UtilityWhenExpr) (evalResult, error) {
	// A standalone `when utility`, plain or enum-targeted, is a one-shot
	// choice. It has no policy and no commitment.
	if !expr.ControllerBound {
		return i.evalStandaloneUtilityWhenExpr(env, pkgName, expr)
	}
	flowBinding, ok := env.lookup(flowInstanceBindingName)
	if !ok || flowBinding.value.Kind != ValueFlow || flowBinding.value.Flow == nil {
		return evalResult{}, fmt.Errorf("runtime invariant violation: utility when requires flow instance context")
	}
	instance := flowBinding.value.Flow

	hysteresisResult, err := i.evalExpr(env, pkgName, expr.Policy.Hysteresis)
	if err != nil {
		return evalResult{}, err
	}
	if hysteresisResult.hasError {
		return evalResult{hasError: true, errorVal: hysteresisResult.errorVal}, nil
	}
	if hysteresisResult.value.Kind != ValueInt {
		return evalResult{}, fmt.Errorf("runtime invariant violation: utility when policy hysteresis must be Int, got %s", hysteresisResult.value.Kind)
	}

	minCommitResult, err := i.evalExpr(env, pkgName, expr.Policy.MinCommit)
	if err != nil {
		return evalResult{}, err
	}
	if minCommitResult.hasError {
		return evalResult{hasError: true, errorVal: minCommitResult.errorVal}, nil
	}
	if minCommitResult.value.Kind != ValueInt {
		return evalResult{}, fmt.Errorf("runtime invariant violation: utility when policy min_commit must be Int, got %s", minCommitResult.value.Kind)
	}
	hysteresis := hysteresisResult.value.Int
	minCommit := minCommitResult.value.Int

	// The cases are visited in source order: a condition, and its score only
	// when the condition holds. No value is evaluated yet.
	type candidate struct {
		arm   int
		score int64
	}
	validCandidates := make([]candidate, 0, len(expr.Cases))
	for index, whenCase := range expr.Cases {
		condition, err := i.evalExpr(env, pkgName, whenCase.Condition)
		if err != nil {
			return evalResult{}, err
		}
		if condition.hasError {
			return evalResult{hasError: true, errorVal: condition.errorVal}, nil
		}
		if condition.value.Kind != ValueBool {
			return evalResult{}, fmt.Errorf("runtime invariant violation: utility when case condition must be Bool, got %s", condition.value.Kind)
		}
		if !condition.value.Bool {
			continue
		}

		scoreResult, err := i.evalExpr(env, pkgName, whenCase.Score)
		if err != nil {
			return evalResult{}, err
		}
		if scoreResult.hasError {
			return evalResult{hasError: true, errorVal: scoreResult.errorVal}, nil
		}
		if scoreResult.value.Kind != ValueInt {
			return evalResult{}, fmt.Errorf("runtime invariant violation: utility when case score must be Int, got %s", scoreResult.value.Kind)
		}

		validCandidates = append(validCandidates, candidate{arm: index, score: scoreResult.value.Int})
	}

	// The highest score leads and the earliest case leads a tie. With no case
	// valid, the else arm leads.
	next := candidate{arm: utilityElseArm, score: 0}
	if len(validCandidates) > 0 {
		next = validCandidates[0]
		for _, c := range validCandidates[1:] {
			if c.score > next.score {
				next = c
			}
		}
	}

	// The committed arm keeps its place while its condition still holds and
	// either it has not been held for min_commit evaluations or the leader
	// does not beat it by more than hysteresis. Both scores are the ones of
	// this evaluation.
	siteState := instance.UtilityWhenSites[expr.SiteID]
	if siteState.HasCurrent {
		if siteState.Arm != utilityElseArm && (siteState.Arm < 0 || siteState.Arm >= len(expr.Cases)) {
			return evalResult{}, fmt.Errorf("runtime invariant violation: utility when site %d is committed to arm %d of %d", expr.SiteID, siteState.Arm, len(expr.Cases))
		}
		for _, committed := range validCandidates {
			if committed.arm != siteState.Arm {
				continue
			}
			commitActive := siteState.CommitAge < minCommit
			hysteresisBlocks := next.score <= committed.score+hysteresis
			if commitActive || hysteresisBlocks {
				next = committed
			}
			break
		}
	}

	// Only the selected arm's value is evaluated.
	selected := expr.Else
	if next.arm != utilityElseArm {
		selected = expr.Cases[next.arm].Value
	}
	valueResult, err := i.evalExpr(env, pkgName, selected)
	if err != nil {
		return evalResult{}, err
	}
	if valueResult.hasError {
		return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
	}

	updated := siteState
	if !updated.HasCurrent || updated.Arm != next.arm {
		updated = utilityWhenSiteState{HasCurrent: true, Arm: next.arm, CommitAge: 1}
	} else {
		updated.CommitAge++
	}
	instance.UtilityWhenSites[expr.SiteID] = updated

	return evalResult{value: valueResult.value}, nil
}

// evalStandaloneUtilityWhenExpr evaluates the conditions in source order, a
// score only when its condition holds, and then the value of the selected
// case alone, or the else value when no condition held. The highest score
// wins and the earliest case wins a tie.
func (i interpreter) evalStandaloneUtilityWhenExpr(env *environment, pkgName string, expr ast.UtilityWhenExpr) (evalResult, error) {
	type candidate struct {
		valueExpr ast.Expr
		score     int64
	}
	validCandidates := make([]candidate, 0, len(expr.Cases))
	for _, whenCase := range expr.Cases {
		condition, err := i.evalExpr(env, pkgName, whenCase.Condition)
		if err != nil {
			return evalResult{}, err
		}
		if condition.hasError {
			return evalResult{hasError: true, errorVal: condition.errorVal}, nil
		}
		if condition.value.Kind != ValueBool {
			return evalResult{}, fmt.Errorf("runtime invariant violation: utility when case condition must be Bool, got %s", condition.value.Kind)
		}
		if !condition.value.Bool {
			continue
		}

		scoreResult, err := i.evalExpr(env, pkgName, whenCase.Score)
		if err != nil {
			return evalResult{}, err
		}
		if scoreResult.hasError {
			return evalResult{hasError: true, errorVal: scoreResult.errorVal}, nil
		}
		if scoreResult.value.Kind != ValueInt {
			return evalResult{}, fmt.Errorf("runtime invariant violation: utility when case score must be Int, got %s", scoreResult.value.Kind)
		}
		validCandidates = append(validCandidates, candidate{valueExpr: whenCase.Value, score: scoreResult.value.Int})
	}

	selectedExpr := expr.Else
	if len(validCandidates) > 0 {
		next := validCandidates[0]
		for _, c := range validCandidates[1:] {
			if c.score > next.score {
				next = c
			}
		}
		selectedExpr = next.valueExpr
	}
	if selectedExpr == nil {
		return evalResult{}, fmt.Errorf("runtime invariant violation: utility when could not select value")
	}
	valueResult, err := i.evalExpr(env, pkgName, selectedExpr)
	if err != nil {
		return evalResult{}, err
	}
	if valueResult.hasError {
		return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
	}
	return evalResult{value: valueResult.value}, nil
}

func (i interpreter) evalSwitchExpr(env *environment, pkgName string, expr ast.SwitchExpr) (evalResult, error) {
	if expr.Subject == nil {
		for _, switchCase := range expr.Cases {
			condition, err := i.evalExpr(env, pkgName, switchCase.Match)
			if err != nil {
				return evalResult{}, err
			}
			if condition.hasError {
				return evalResult{hasError: true, errorVal: condition.errorVal}, nil
			}
			if condition.value.Kind != ValueBool {
				return evalResult{}, fmt.Errorf("runtime invariant violation: condition switch case must be Bool, got %s", condition.value.Kind)
			}
			if !condition.value.Bool {
				continue
			}
			return i.evalExpr(env, pkgName, switchCase.Value)
		}
		if expr.Else != nil {
			return i.evalExpr(env, pkgName, expr.Else)
		}
		return evalResult{}, fmt.Errorf("runtime invariant violation: condition switch requires else arm")
	}

	subject, err := i.evalExpr(env, pkgName, expr.Subject)
	if err != nil {
		return evalResult{}, err
	}
	if subject.hasError {
		return evalResult{hasError: true, errorVal: subject.errorVal}, nil
	}

	for _, switchCase := range expr.Cases {
		matched, err := i.switchCaseMatches(env, pkgName, subject.value, switchCase.Match)
		if err != nil {
			return evalResult{}, err
		}
		if !matched {
			continue
		}
		return i.evalExpr(env, pkgName, switchCase.Value)
	}
	if expr.Else != nil {
		return i.evalExpr(env, pkgName, expr.Else)
	}
	return evalResult{}, fmt.Errorf("runtime invariant violation: non-exhaustive switch without else")
}

func (i interpreter) evalMatchExpr(env *environment, pkgName string, expr ast.MatchExpr) (evalResult, error) {
	subject, err := i.evalExpr(env, pkgName, expr.Subject)
	if err != nil {
		return evalResult{}, err
	}
	if subject.hasError {
		return evalResult{hasError: true, errorVal: subject.errorVal}, nil
	}
	if subject.value.Kind != ValueEnum {
		return evalResult{}, fmt.Errorf("runtime invariant violation: match subject must be enum, got %s", subject.value.Kind)
	}
	for _, matchCase := range expr.Cases {
		if subject.value.Enum.Variant != matchCase.Variant {
			continue
		}
		caseEnv := newEnvironment(env)
		if matchCase.Binding != "" {
			if subject.value.Enum.Payload == nil {
				return evalResult{}, fmt.Errorf("runtime invariant violation: match case '%s' requested payload on tag-only variant", matchCase.Variant)
			}
			caseEnv.define(matchCase.Binding, *subject.value.Enum.Payload, false)
		}
		return i.evalExpr(caseEnv, pkgName, matchCase.Value)
	}
	return evalResult{}, fmt.Errorf("runtime invariant violation: non-exhaustive match over enum '%s'", subject.value.Enum.TypeName)
}

func (i interpreter) switchCaseMatches(env *environment, pkgName string, subject Value, matchExpr ast.Expr) (bool, error) {
	if variant, ok := optionCaseLabel(matchExpr); ok {
		// A label names a variant. It is not evaluated, so a value named
		// `Option` in scope does not come into it.
		return subject.Kind == ValueEnum && subject.Enum.TypeName == ast.OptionTypeName && subject.Enum.Variant == variant, nil
	}
	caseValueResult, err := i.evalExpr(env, pkgName, matchExpr)
	if err != nil {
		return false, err
	}
	if caseValueResult.hasError {
		return false, fmt.Errorf("runtime invariant violation: case label evaluation produced error")
	}
	caseValue := caseValueResult.value
	if !subject.Dimension.IsDimensionless() || !caseValue.Dimension.IsDimensionless() {
		return false, fmt.Errorf("runtime invariant violation: switch case values must be dimensionless")
	}
	if subject.Kind != caseValue.Kind {
		return false, nil
	}

	switch subject.Kind {
	case ValueInt:
		return subject.Int == caseValue.Int, nil
	case ValueFloat:
		return subject.Float == caseValue.Float, nil
	case ValueBool:
		return subject.Bool == caseValue.Bool, nil
	case ValueString:
		return subject.Text == caseValue.Text, nil
	case ValueEnum:
		return subject.Enum.TypeName == caseValue.Enum.TypeName && subject.Enum.Variant == caseValue.Enum.Variant, nil
	default:
		return false, fmt.Errorf("runtime invariant violation: unsupported switch subject kind %s", subject.Kind)
	}
}

func (i interpreter) evalCallExpr(env *environment, pkgName string, expr ast.CallExpr) (evalResult, error) {
	if construction, ok := ast.AsOptionConstruction(expr); ok {
		return i.evalOptionConstruction(env, pkgName, construction)
	}
	if enumName, variantName, ok := enumVariantFromCallee(expr.Callee); ok {
		enumDecl, enumTypeName, exists := i.lookupEnumDecl(pkgName, enumName)
		if !exists {
			goto regularCall
		}
		variant, exists := lookupEnumVariant(enumDecl, variantName)
		if !exists {
			return evalResult{}, fmt.Errorf("runtime invariant violation: enum '%s' has no variant '%s'", enumName, variantName)
		}
		if variant.Payload == nil {
			if len(expr.Arguments) != 0 {
				return evalResult{}, fmt.Errorf("runtime invariant violation: enum '%s' variant '%s' does not accept a payload", enumName, variantName)
			}
			return evalResult{value: Value{Kind: ValueEnum, Enum: EnumValue{TypeName: enumTypeName, Variant: variantName}}}, nil
		}
		if len(expr.Arguments) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: enum '%s' variant '%s' requires exactly 1 payload argument", enumName, variantName)
		}
		payload, err := i.evalExpr(env, pkgName, expr.Arguments[0])
		if err != nil {
			return evalResult{}, err
		}
		if payload.hasError {
			return evalResult{hasError: true, errorVal: payload.errorVal}, nil
		}
		payloadValue := i.conform(payload.value, *variant.Payload, packageForTypeName(pkgName, enumTypeName))
		return evalResult{value: Value{Kind: ValueEnum, Enum: EnumValue{TypeName: enumTypeName, Variant: variantName, Payload: &payloadValue}}}, nil
	}

regularCall:
	calleeName, hasDirectName := flattenDirectCallName(expr.Callee)
	if hasDirectName && calleeName == "error" {
		if len(expr.TypeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: error() does not accept type arguments")
		}
		if len(expr.Arguments) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: error() expects 1 argument")
		}
		messageValue, err := i.evalExpr(env, pkgName, expr.Arguments[0])
		if err != nil {
			return evalResult{}, err
		}
		if messageValue.hasError {
			return evalResult{hasError: true, errorVal: messageValue.errorVal}, nil
		}
		if messageValue.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: error() expects String, got %s", messageValue.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueError, Error: ErrorValue{Message: messageValue.value.Text}}}, nil
	}
	if hasDirectName && calleeName == "Int" && len(expr.Arguments) == 1 {
		return evalResult{}, fmt.Errorf("runtime error: Int(...) is not a conversion in Oct because float-to-int conversion must choose a rounding policy explicitly. Use FloorToInt(x), CeilToInt(x), or RoundToInt(x). For sample counts, FloorToInt(sampleRate * duration) is usually intended.")
	}
	if hasDirectName {
		if json, ok := builtin.LookupJson(calleeName); ok {
			callType, typed := ast.CallType(expr)
			if !typed {
				return evalResult{}, fmt.Errorf("runtime invariant violation: %s was called with no type", json.Name())
			}
			return i.evalJsonCall(env, pkgName, json, callType, expr.Arguments)
		}
	}
	if hasDirectName && (builtin.IsName(calleeName) || calleeName == builtin.PrintPart || isUnreservedRandomBuiltinCall(calleeName, pkgName)) {
		return i.evalBuiltinCallExpr(env, pkgName, calleeName, expr.TypeArguments, expr.Arguments)
	}
	if hasDirectName {
		if namespace, symbol, ok := splitTwoSegmentQualifiedName(calleeName); ok {
			if builtinName, mapped := builtin.ResolveNamespacedAlias(namespace, symbol); mapped {
				if _, imported := i.packageImports[pkgName][namespace]; !imported && !builtin.IsCompilerOwnedNamespace(namespace) {
					return evalResult{}, fmt.Errorf("unknown namespace/module '%s'; did you forget `import %s`?", namespace, namespace)
				}
				return i.evalBuiltinCallExpr(env, pkgName, builtinName, expr.TypeArguments, expr.Arguments)
			}
		}
	}
	if hasDirectName && (strings.HasPrefix(calleeName, "Assert.") || strings.HasPrefix(calleeName, "StaticAssert.")) {
		if len(expr.TypeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Assert functions do not accept type arguments")
		}
		if strings.HasPrefix(calleeName, "StaticAssert.") && i.artifactCapability == nil {
			return evalResult{}, fmt.Errorf("StaticAssert requires a compiler-owned static evaluation phase; ordinary runtime execution cannot evaluate it")
		}
		return i.evalAssertCallExpr(env, pkgName, calleeName, expr.Arguments, expr.Line, expr.Column)
	}
	if hasDirectName && calleeName == "SkipTest" {
		if len(expr.TypeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: SkipTest does not accept type arguments")
		}
		return i.evalSkipTestCallExpr(env, pkgName, expr.Arguments)
	}

	functionKey := ""
	var anonymousFunction *AnonymousFunctionValue
	if ident, ok := expr.Callee.(ast.IdentifierExpr); ok {
		if binding, exists := env.lookup(ident.Name); exists && binding.value.Kind == ValueFunc {
			if binding.value.Function.Variant != nil {
				return i.callVariantFunction(env, pkgName, binding.value.Function, expr.Arguments)
			}
			functionKey = binding.value.Function.Key
			anonymousFunction = binding.value.Function.Anonymous
		}
	}
	if functionKey != "" || anonymousFunction != nil {
		// Function-typed locals and parameters shadow package-level lookup.
	} else if hasDirectName {
		functionKey = calleeName
		if !strings.Contains(functionKey, ".") {
			functionKey = pkgName + "." + functionKey
		}
	} else {
		calleeValue, err := i.evalExpr(env, pkgName, expr.Callee)
		if err != nil {
			return evalResult{}, err
		}
		if calleeValue.hasError {
			return evalResult{hasError: true, errorVal: calleeValue.errorVal}, nil
		}
		if calleeValue.value.Kind != ValueFunc {
			return evalResult{}, fmt.Errorf("runtime error: call target must be function value")
		}
		if calleeValue.value.Function.Variant != nil {
			return i.callVariantFunction(env, pkgName, calleeValue.value.Function, expr.Arguments)
		}
		functionKey = calleeValue.value.Function.Key
		anonymousFunction = calleeValue.value.Function.Anonymous
	}
	function, ok := i.functions[functionKey]

	arguments := make([]Value, 0, len(expr.Arguments))
	for _, argumentExpr := range expr.Arguments {
		argument, err := i.evalExpr(env, pkgName, argumentExpr)
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		arguments = append(arguments, argument.value)
	}
	if anonymousFunction != nil {
		result, err := i.executeAnonymousFunction(anonymousFunction, arguments)
		if err != nil {
			return evalResult{}, err
		}
		if result.hasError {
			return evalResult{hasError: true, errorVal: result.errorVal}, nil
		}
		return evalResult{value: result.value}, nil
	}
	if flowDecl, isFlow := i.flows[functionKey]; isFlow {
		targetPkg := pkgName
		if dot := strings.Index(functionKey, "."); dot >= 0 {
			targetPkg = functionKey[:dot]
		}
		instance := i.instantiateFlow(flowDecl, targetPkg, arguments)
		return evalResult{value: Value{Kind: ValueFlow, Flow: instance}}, nil
	}
	targetPkg := pkgName
	functionName := functionKey
	if dot := strings.Index(functionKey, "."); dot >= 0 {
		targetPkg = functionKey[:dot]
		functionName = functionKey[dot+1:]
	}
	if !ok {
		if wrapperFn, wrapperOK := i.wrapperIndex.lookup(targetPkg, functionName); wrapperOK {
			// A wrapper function belongs to its package as a source function
			// does: values cross the package boundary on the way in and out
			// under the same naming rule.
			if targetPkg != pkgName {
				for index := range arguments {
					arguments[index] = dequalifyTargetPackageValue(qualifyCrossPackageValue(cloneValue(arguments[index]), pkgName), targetPkg)
				}
			}
			result, err := i.evalGenericWrapperCall(wrapperFn, arguments)
			if err != nil || result.hasError {
				return result, err
			}
			if targetPkg != pkgName {
				result.value = dequalifyTargetPackageValue(qualifyCrossPackageValue(result.value, targetPkg), pkgName)
			}
			return result, nil
		}
		return evalResult{}, fmt.Errorf("runtime invariant violation: undefined function %s", functionKey)
	}
	if targetPkg != pkgName {
		for index := range arguments {
			arguments[index] = dequalifyTargetPackageValue(qualifyCrossPackageValue(cloneValue(arguments[index]), pkgName), targetPkg)
		}
	}

	result, err := i.executeFunction(function, targetPkg, arguments)
	if err != nil {
		return evalResult{}, err
	}
	if result.hasError {
		return evalResult{hasError: true, errorVal: result.errorVal}, nil
	}
	if targetPkg != pkgName {
		result.value = dequalifyTargetPackageValue(qualifyCrossPackageValue(result.value, targetPkg), pkgName)
	}
	return evalResult{value: result.value}, nil
}

func (i interpreter) evalAssertCallExpr(env *environment, pkgName string, callee string, argumentExprs []ast.Expr, line, column int) (evalResult, error) {
	isStatic := strings.HasPrefix(callee, "StaticAssert.")
	fail := func(message string) (evalResult, error) {
		if isStatic {
			return evalResult{}, fmt.Errorf("static assertion failed in %s: %s", i.currentFunctionName, message)
		}
		return evalResult{}, fmt.Errorf("assertion failed: %s", message)
	}
	recordAssertion := func() {
		if i.assertRecorder != nil {
			i.assertRecorder()
		}
	}

	evalArg := func(index int) (evalResult, error) {
		argument, err := i.evalExpr(env, pkgName, argumentExprs[index])
		if err != nil {
			return evalResult{}, err
		}
		return argument, nil
	}

	normalized := strings.TrimPrefix(callee, "Static")
	switch normalized {
	case "Assert.True":
		recordAssertion()
		var previous *staticProofTrace
		if isStatic {
			identity := fmt.Sprintf("%s.%s:%d:%d", pkgName, i.currentFunctionName, line, column)
			previous = i.staticProofs.begin(identity)
		}
		condition, err := evalArg(0)
		if err != nil {
			if isStatic {
				i.staticProofs.finish(previous, false)
			}
			return evalResult{}, err
		}
		if condition.hasError {
			if isStatic {
				i.staticProofs.finish(previous, false)
			}
			return evalResult{hasError: true, errorVal: condition.errorVal}, nil
		}
		if isStatic {
			i.staticProofs.finish(previous, condition.value.Bool)
		}
		message, err := evalArg(1)
		if err != nil {
			return evalResult{}, err
		}
		if message.hasError {
			return evalResult{hasError: true, errorVal: message.errorVal}, nil
		}
		if !condition.value.Bool {
			return fail(message.value.Text)
		}
	case "Assert.False":
		recordAssertion()
		condition, err := evalArg(0)
		if err != nil {
			return evalResult{}, err
		}
		if condition.hasError {
			return evalResult{hasError: true, errorVal: condition.errorVal}, nil
		}
		message, err := evalArg(1)
		if err != nil {
			return evalResult{}, err
		}
		if message.hasError {
			return evalResult{hasError: true, errorVal: message.errorVal}, nil
		}
		if condition.value.Bool {
			return fail(message.value.Text)
		}
	case "Assert.Equal":
		recordAssertion()
		expected, err := evalArg(0)
		if err != nil {
			return evalResult{}, err
		}
		if expected.hasError {
			return evalResult{hasError: true, errorVal: expected.errorVal}, nil
		}
		actual, err := evalArg(1)
		if err != nil {
			return evalResult{}, err
		}
		if actual.hasError {
			return evalResult{hasError: true, errorVal: actual.errorVal}, nil
		}
		message, err := evalArg(2)
		if err != nil {
			return evalResult{}, err
		}
		if message.hasError {
			return evalResult{hasError: true, errorVal: message.errorVal}, nil
		}
		if !valuesEqual(expected.value, actual.value) {
			return fail(fmt.Sprintf("%s; expected %s, actual %s", message.value.Text, expected.value.String(), actual.value.String()))
		}
	case "Assert.Near":
		recordAssertion()
		expected, err := evalArg(0)
		if err != nil {
			return evalResult{}, err
		}
		if expected.hasError {
			return evalResult{hasError: true, errorVal: expected.errorVal}, nil
		}
		actual, err := evalArg(1)
		if err != nil {
			return evalResult{}, err
		}
		if actual.hasError {
			return evalResult{hasError: true, errorVal: actual.errorVal}, nil
		}
		tolerance, err := evalArg(2)
		if err != nil {
			return evalResult{}, err
		}
		if tolerance.hasError {
			return evalResult{hasError: true, errorVal: tolerance.errorVal}, nil
		}
		message, err := evalArg(3)
		if err != nil {
			return evalResult{}, err
		}
		if message.hasError {
			return evalResult{hasError: true, errorVal: message.errorVal}, nil
		}
		if math.Abs(expected.value.Float-actual.value.Float) > tolerance.value.Float {
			return fail(message.value.Text)
		}
	case "Assert.Error":
		recordAssertion()
		result, err := evalArg(0)
		if err != nil {
			return evalResult{}, err
		}
		message, err := evalArg(1)
		if err != nil {
			return evalResult{}, err
		}
		if message.hasError {
			return evalResult{hasError: true, errorVal: message.errorVal}, nil
		}
		if !result.hasError {
			return fail(message.value.Text)
		}
	case "Assert.LGTM":
		recordAssertion()
		result, err := evalArg(0)
		if err != nil {
			return evalResult{}, err
		}
		message, err := evalArg(1)
		if err != nil {
			return evalResult{}, err
		}
		if message.hasError {
			return evalResult{hasError: true, errorVal: message.errorVal}, nil
		}
		if result.hasError {
			return fail(fmt.Sprintf("%s\nunderlying error: %s", message.value.Text, result.errorVal))
		}
		return evalResult{value: result.value}, nil
	default:
		return evalResult{}, fmt.Errorf("runtime invariant violation: unsupported Assert function %s", callee)
	}
	return evalResult{}, nil
}

func (i interpreter) evalSkipTestCallExpr(env *environment, pkgName string, argumentExprs []ast.Expr) (evalResult, error) {
	if len(argumentExprs) != 1 {
		return evalResult{}, fmt.Errorf("runtime invariant violation: SkipTest expects 1 argument")
	}
	reason, err := i.evalExpr(env, pkgName, argumentExprs[0])
	if err != nil {
		return evalResult{}, err
	}
	if reason.hasError {
		return evalResult{hasError: true, errorVal: reason.errorVal}, nil
	}
	if reason.value.Kind != ValueString {
		return evalResult{}, fmt.Errorf("runtime invariant violation: SkipTest expects String, got %s", reason.value.Kind)
	}
	text := strings.TrimSpace(reason.value.Text)
	if text == "" {
		return evalResult{}, fmt.Errorf("SkipTest reason must be non-empty")
	}
	return evalResult{}, SkipTestError{Reason: text}
}

func valuesEqual(left Value, right Value) bool {
	if left.Kind != right.Kind || left.Dimension != right.Dimension {
		return false
	}
	switch left.Kind {
	case ValueBool:
		return left.Bool == right.Bool
	case ValueInt:
		return left.Int == right.Int
	case ValueFloat:
		return left.Float == right.Float
	case ValueComplex:
		return left.Complex == right.Complex
	case ValueString:
		return left.Text == right.Text
	case ValueEnum:
		if left.Enum.TypeName != right.Enum.TypeName || left.Enum.Variant != right.Enum.Variant {
			return false
		}
		switch {
		case left.Enum.Payload == nil && right.Enum.Payload == nil:
			return true
		case left.Enum.Payload == nil || right.Enum.Payload == nil:
			return false
		default:
			return valuesEqual(*left.Enum.Payload, *right.Enum.Payload)
		}
	case ValueArray:
		if len(left.Array) != len(right.Array) {
			return false
		}
		for index := range left.Array {
			if !valuesEqual(left.Array[index], right.Array[index]) {
				return false
			}
		}
		return true
	case ValueRecord:
		if left.Record.TypeName != right.Record.TypeName || len(left.Record.Fields) != len(right.Record.Fields) {
			return false
		}
		for name, leftField := range left.Record.Fields {
			rightField, ok := right.Record.Fields[name]
			if !ok || !valuesEqual(leftField, rightField) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func qualifyCrossPackageValue(value Value, pkgName string) Value {
	switch value.Kind {
	case ValueRecord:
		if value.Record.TypeName != "" && !strings.Contains(value.Record.TypeName, ".") {
			value.Record.TypeName = pkgName + "." + value.Record.TypeName
		}
		for fieldName, fieldValue := range value.Record.Fields {
			value.Record.Fields[fieldName] = qualifyCrossPackageValue(fieldValue, pkgName)
		}
	case ValueEnum:
		// `Option` is one type for the whole program and belongs to no package.
		if !strings.Contains(value.Enum.TypeName, ".") && value.Enum.TypeName != ast.OptionTypeName {
			value.Enum.TypeName = pkgName + "." + value.Enum.TypeName
		}
		if value.Enum.Payload != nil {
			payload := qualifyCrossPackageValue(*value.Enum.Payload, pkgName)
			value.Enum.Payload = &payload
		}
	case ValueArray:
		for index := range value.Array {
			value.Array[index] = qualifyCrossPackageValue(value.Array[index], pkgName)
		}
	case ValueVector:
		for index := range value.Vector {
			value.Vector[index] = qualifyCrossPackageValue(value.Vector[index], pkgName)
		}
	case ValueMatrix:
		for index := range value.Matrix.Elements {
			value.Matrix.Elements[index] = qualifyCrossPackageValue(value.Matrix.Elements[index], pkgName)
		}
	case ValueTuple:
		for index := range value.Tuple {
			value.Tuple[index] = qualifyCrossPackageValue(value.Tuple[index], pkgName)
		}
	case ValueDiffOp:
		if value.DiffOp.Operand != nil {
			operand := qualifyCrossPackageValue(*value.DiffOp.Operand, pkgName)
			value.DiffOp.Operand = &operand
		}
	case ValueFieldOp:
		if value.FieldOp.Left != nil {
			left := qualifyCrossPackageValue(*value.FieldOp.Left, pkgName)
			value.FieldOp.Left = &left
		}
		if value.FieldOp.Right != nil {
			right := qualifyCrossPackageValue(*value.FieldOp.Right, pkgName)
			value.FieldOp.Right = &right
		}
	}
	return value
}

// Values are qualified when they leave their declaring package so callers can
// distinguish same-named records and enums. Restore the target package's local
// identity before executing one of its functions; enum constants evaluated in
// that function intentionally use the package-local identity.
func dequalifyTargetPackageValue(value Value, pkgName string) Value {
	prefix := pkgName + "."
	switch value.Kind {
	case ValueRecord:
		value.Record.TypeName = strings.TrimPrefix(value.Record.TypeName, prefix)
		for fieldName, fieldValue := range value.Record.Fields {
			value.Record.Fields[fieldName] = dequalifyTargetPackageValue(fieldValue, pkgName)
		}
	case ValueEnum:
		value.Enum.TypeName = strings.TrimPrefix(value.Enum.TypeName, prefix)
		if value.Enum.Payload != nil {
			payload := dequalifyTargetPackageValue(*value.Enum.Payload, pkgName)
			value.Enum.Payload = &payload
		}
	case ValueArray:
		for index := range value.Array {
			value.Array[index] = dequalifyTargetPackageValue(value.Array[index], pkgName)
		}
	case ValueVector:
		for index := range value.Vector {
			value.Vector[index] = dequalifyTargetPackageValue(value.Vector[index], pkgName)
		}
	case ValueMatrix:
		for index := range value.Matrix.Elements {
			value.Matrix.Elements[index] = dequalifyTargetPackageValue(value.Matrix.Elements[index], pkgName)
		}
	case ValueTuple:
		for index := range value.Tuple {
			value.Tuple[index] = dequalifyTargetPackageValue(value.Tuple[index], pkgName)
		}
	}
	return value
}

func (i interpreter) evalBuiltinCallExpr(env *environment, pkgName string, callee string, typeArguments []ast.TypeRef, argumentExprs []ast.Expr) (evalResult, error) {
	callee = builtin.CanonicalName(callee)
	if err := builtin.ValidateCallShape(callee, len(argumentExprs), len(typeArguments)); err != nil {
		return evalResult{}, fmt.Errorf("runtime invariant violation: %w", err)
	}
	if i.requestDiscovery && (callee == "Print" || builtin.IsPrintCollection(callee) || isEntropyRandomBuiltin(callee, pkgName) || callee == "WriteOctagon" || callee == "LoadOctagon") {
		return evalResult{}, fmt.Errorf("capability request is not statically discoverable: provider attempted effectful operation %s", callee)
	}
	if callee == "PlotLine" || callee == "PlotScatter" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s does not accept type arguments", callee)
		}
		value, err := i.evalPlotBuiltinCallExpr(env, pkgName, callee, argumentExprs)
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: value}, nil
	}
	if callee == "WriteOctagon" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: WriteOctagon does not accept type arguments")
		}
		return i.evalWriteOctagonBuiltinCallExpr(env, pkgName, argumentExprs)
	}
	if callee == "LoadOctagon" {
		return i.evalLoadOctagonBuiltinCallExpr(env, pkgName, typeArguments, argumentExprs)
	}
	if callee == "TupleProbe" || callee == "BoolIntProbe" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s does not accept type arguments", callee)
		}
		if len(argumentExprs) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 0 arguments", callee)
		}
		if callee == "TupleProbe" {
			return evalResult{value: Value{Kind: ValueTuple, Tuple: []Value{{Kind: ValueInt, Int: 1}, {Kind: ValueInt, Int: 2}}}}, nil
		}
		return evalResult{value: Value{Kind: ValueTuple, Tuple: []Value{{Kind: ValueBool, Bool: true}, {Kind: ValueInt, Int: 7}}}}, nil
	}
	if random, ok := builtin.ResolveRandomCall(callee, pkgName); ok {
		if i.artifactCapability != nil && random.Kind == builtin.RandomEntropy {
			return evalResult{}, fmt.Errorf("artifact evaluation rejected ambient randomness operation %s", callee)
		}
		args := make([]Value, 0, len(argumentExprs))
		for _, a := range argumentExprs {
			r, err := i.evalExpr(env, pkgName, a)
			if err != nil {
				return evalResult{}, err
			}
			if r.hasError {
				return evalResult{hasError: true, errorVal: r.errorVal}, nil
			}
			args = append(args, r.value)
		}
		if random.Namespace == builtin.EntropyNamespace {
			return evalEntropyBuiltin(random, args)
		}
		value, err := evalRandomStreamBuiltin(random, pkgName, args)
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: value}, nil
	}
	if i.wrappers.has(callee) {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s does not accept type arguments", callee)
		}
		return i.wrappers.eval(&i, env, pkgName, callee, argumentExprs)
	}
	if callee == "UIText" || callee == "UIButton" || callee == "UIColumn" || callee == "UIRow" || callee == "UICanvas" || callee == "UIGrid" || callee == "UIGridRows" || callee == "UISpacer" || callee == "UIPlaceAbsolute" || callee == "UIPlaceAnchored" || callee == "UIMount" || callee == "UIPatch" || callee == "UIUnmount" || callee == "UIEmit" || callee == "UIDrainEvents" || callee == "UISignature" || callee == "UIStyleNode" || callee == "UIPlaceSpan" || callee == "UIRegion" || callee == "UIArrange" || callee == "UIStack" || callee == "UISizing" || callee == "UINudge" || callee == "UIKeyed" || callee == "UIGridMatrix" || callee == "UISkip" || callee == "UISpan" || callee == "UIButtonMsg" || callee == "UITextWith" || callee == "UICheckbox" || callee == "UITextField" || callee == "UISlider" || callee == "UIStyleStates" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s does not accept type arguments", callee)
		}
		return i.evalUIBuiltinCallExpr(env, pkgName, callee, argumentExprs)
	}
	if callee == "Append" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Append does not accept type arguments")
		}
		return i.evalAppendBuiltinCallExpr(env, pkgName, argumentExprs)
	}
	if callee == "ArrayCrossSection" || callee == "Array.CrossSection" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Array.CrossSection does not accept type arguments")
		}
		return i.evalArrayCrossSectionBuiltinCallExpr(env, pkgName, argumentExprs)
	}
	if callee == "ArrayWhere" || callee == "Array.Where" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Array.Where does not accept type arguments")
		}
		return i.evalArrayWhereBuiltinCallExpr(env, pkgName, argumentExprs)
	}
	if callee == "Query.First" || callee == "Query.Any" || callee == "Query.Count" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s does not accept type arguments", callee)
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects one yielding flow", callee)
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil || argument.value.Flow.Decl.YieldType == nil || argument.value.Flow.Decl.TurnInput != nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s requires a no-input yielding flow", callee)
		}
		count := int64(0)
		for !argument.value.Flow.Completed {
			if err := i.checkCancelled(); err != nil {
				return evalResult{}, err
			}
			if err := i.stepFlow(argument.value.Flow, nil); err != nil {
				return evalResult{}, err
			}
			if !argument.value.Flow.HasYield {
				continue
			}
			switch callee {
			case "Query.First":
				return evalResult{value: cloneValue(argument.value.Flow.LastYield)}, nil
			case "Query.Any":
				return evalResult{value: Value{Kind: ValueBool, Bool: true}}, nil
			default:
				count++
			}
		}
		switch callee {
		case "Query.First":
			return evalResult{hasError: true, errorVal: Value{Kind: ValueError, Error: ErrorValue{Message: "Query.First found no value"}}}, nil
		case "Query.Any":
			return evalResult{value: Value{Kind: ValueBool, Bool: false}}, nil
		default:
			return evalResult{value: Value{Kind: ValueInt, Int: count}}, nil
		}
	}
	if callee == "Step" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Step does not accept type arguments")
		}
		if len(argumentExprs) < 1 || len(argumentExprs) > 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Step expects 1 or 2 arguments")
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Step expects FlowInstance argument")
		}
		var input *Value
		if len(argumentExprs) == 2 {
			resolved, err := i.evalExpr(env, pkgName, argumentExprs[1])
			if err != nil {
				return evalResult{}, err
			}
			if resolved.hasError {
				return evalResult{hasError: true, errorVal: resolved.errorVal}, nil
			}
			input = &resolved.value
		}
		if err := i.stepFlow(argument.value.Flow, input); err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{}}, nil
	}
	if callee == "DidYield" || callee == "Yielded" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects FlowInstance", callee)
		}
		if callee == "DidYield" {
			return evalResult{value: Value{Kind: ValueBool, Bool: argument.value.Flow.HasYield}}, nil
		}
		if !argument.value.Flow.HasYield {
			return evalResult{hasError: true, errorVal: Value{Kind: ValueError, Error: ErrorValue{Message: "Yielded() called when the last turn did not yield"}}}, nil
		}
		return evalResult{value: cloneValue(argument.value.Flow.LastYield)}, nil
	}
	if callee == "Active" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Active does not accept type arguments")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Active expects 1 argument")
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Active expects FlowInstance argument")
		}
		return evalResult{value: Value{Kind: ValueString, Text: argument.value.Flow.CurrentState}}, nil
	}
	if callee == "Result" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Result does not accept type arguments")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Result expects 1 argument")
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Result expects FlowInstance argument")
		}
		if !argument.value.Flow.Completed {
			return evalResult{hasError: true, errorVal: Value{Kind: ValueError, Error: ErrorValue{Message: "Result() called before flow completion"}}}, nil
		}
		return evalResult{value: argument.value.Flow.Result}, nil
	}
	if callee == "Complete" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Complete does not accept type arguments")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Complete expects 1 argument")
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Complete expects FlowInstance argument")
		}
		return evalResult{value: Value{Kind: ValueBool, Bool: argument.value.Flow.Completed}}, nil
	}
	if callee == "StateHistory" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StateHistory does not accept type arguments")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StateHistory expects 1 argument")
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StateHistory expects FlowInstance argument")
		}
		return evalResult{value: flowStateHistoryValue(argument.value.Flow)}, nil
	}
	if callee == "ResumeTarget" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: ResumeTarget does not accept type arguments")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: ResumeTarget expects 1 argument")
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: ResumeTarget expects FlowInstance argument")
		}
		target := ""
		if argument.value.Flow.HasResumeTarget {
			target = argument.value.Flow.ResumeTarget
		}
		return evalResult{value: Value{Kind: ValueString, Text: target}}, nil
	}
	if callee == "BoardSnapshot" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: BoardSnapshot does not accept type arguments")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: BoardSnapshot expects 1 argument")
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueFlow || argument.value.Flow == nil {
			return evalResult{}, fmt.Errorf("runtime invariant violation: BoardSnapshot expects FlowInstance argument")
		}
		snapshot, ok := flowBoardSnapshotValue(argument.value.Flow)
		if !ok {
			return evalResult{hasError: true, errorVal: Value{Kind: ValueError, Error: ErrorValue{Message: "BoardSnapshot() requires a flow with a declared board"}}}, nil
		}
		return evalResult{value: snapshot}, nil
	}
	if callee == "FFT" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: FFT does not accept type arguments")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: FFT expects 1 argument")
		}
		argument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if argument.hasError {
			return evalResult{hasError: true, errorVal: argument.errorVal}, nil
		}
		if argument.value.Kind != ValueArray {
			return evalResult{}, fmt.Errorf("runtime invariant violation: FFT expects Complex[] argument")
		}
		transformed, err := fftTransform(i.fftEngine, argument.value.Array, i.inPrometheus)
		if err != nil {
			return evalResult{hasError: true, errorVal: Value{Kind: ValueError, Error: ErrorValue{Message: err.Error()}}}, nil
		}
		return evalResult{value: Value{Kind: ValueArray, Array: transformed}}, nil
	}
	if callee == "StringFrom" {
		if len(typeArguments) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: String.From requires exactly 1 type argument")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: String.From expects 1 argument")
		}
		valueResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if valueResult.hasError {
			return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
		}
		arg := typeArguments[0]
		if arg.IsArray || arg.VectorOf != nil || arg.MatrixOf != nil || arg.Package != "" {
			return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<T> supports Int, Float, Bool, and String in M0")
		}
		switch arg.Name {
		case "Int":
			if valueResult.value.Kind != ValueInt {
				return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<Int> expects Int")
			}
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatInt(valueResult.value.Int, 10)}}, nil
		case "Float":
			if valueResult.value.Kind != ValueFloat {
				return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<Float> expects Float")
			}
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatFloat(valueResult.value.Float, 'g', -1, 64)}}, nil
		case "Bool":
			if valueResult.value.Kind != ValueBool {
				return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<Bool> expects Bool")
			}
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatBool(valueResult.value.Bool)}}, nil
		case "String":
			if valueResult.value.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<String> expects String")
			}
			return evalResult{value: valueResult.value}, nil
		default:
			return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<T> supports Int, Float, Bool, and String in M0")
		}
	}
	if len(typeArguments) != 0 && callee != "Matrix.zeros" && callee != "Matrix.identity" {
		return evalResult{}, fmt.Errorf("runtime invariant violation: %s does not accept type arguments", callee)
	}

	if callee == "Pi" || callee == "E" {
		if len(argumentExprs) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 0 arguments", callee)
		}
		if callee == "Pi" {
			return evalResult{value: Value{Kind: ValueFloat, Float: math.Pi}}, nil
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.E}}, nil
	}
	if callee == "I" {
		if len(argumentExprs) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 0 arguments", callee)
		}
		return evalResult{value: Value{Kind: ValueComplex, Complex: complex(0, 1)}}, nil
	}
	if callee == "Complex" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 2 arguments", callee)
		}
		reResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if reResult.hasError {
			return evalResult{hasError: true, errorVal: reResult.errorVal}, nil
		}
		imResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if imResult.hasError {
			return evalResult{hasError: true, errorVal: imResult.errorVal}, nil
		}
		if !reResult.value.Dimension.IsDimensionless() || !imResult.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Complex requires dimensionless input")
		}
		reValue, err := numericValueAsFloat(reResult.value, "Complex")
		if err != nil {
			return evalResult{}, err
		}
		imValue, err := numericValueAsFloat(imResult.value, "Complex")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueComplex, Complex: complex(reValue, imValue)}}, nil
	}
	if callee == "ComplexPolar" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 2 arguments", callee)
		}
		rResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if rResult.hasError {
			return evalResult{hasError: true, errorVal: rResult.errorVal}, nil
		}
		thetaResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if thetaResult.hasError {
			return evalResult{hasError: true, errorVal: thetaResult.errorVal}, nil
		}
		if !rResult.value.Dimension.IsDimensionless() || !thetaResult.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: ComplexPolar requires dimensionless input")
		}
		rValue, err := numericValueAsFloat(rResult.value, "ComplexPolar")
		if err != nil {
			return evalResult{}, err
		}
		thetaValue, err := numericValueAsFloat(thetaResult.value, "ComplexPolar")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueComplex, Complex: cmplx.Rect(rValue, thetaValue)}}, nil
	}
	if callee == "Require" {
		// Type checking has already evaluated and accepted this compiler-owned
		// assertion. Interpreted execution observes the same erasure as Go.
		return evalResult{value: Value{}}, nil
	}
	if callee == "Atan2" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 2 arguments", callee)
		}
		yArgument, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if yArgument.hasError {
			return evalResult{hasError: true, errorVal: yArgument.errorVal}, nil
		}
		xArgument, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if xArgument.hasError {
			return evalResult{hasError: true, errorVal: xArgument.errorVal}, nil
		}
		if !yArgument.value.Dimension.IsDimensionless() || !xArgument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Atan2 requires dimensionless input")
		}
		yValue, err := numericValueAsFloat(yArgument.value, "Atan2")
		if err != nil {
			return evalResult{}, err
		}
		xValue, err := numericValueAsFloat(xArgument.value, "Atan2")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Atan2(yValue, xValue)}}, nil
	}
	if callee == "FormatFloat" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 2 arguments", callee)
		}
		valueResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if valueResult.hasError {
			return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
		}
		precisionResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if precisionResult.hasError {
			return evalResult{hasError: true, errorVal: precisionResult.errorVal}, nil
		}
		if valueResult.value.Kind != ValueFloat || precisionResult.value.Kind != ValueInt {
			return evalResult{}, fmt.Errorf("runtime invariant violation: FormatFloat expects (Float, Int)")
		}
		if precisionResult.value.Int < 0 {
			return evalResult{}, fmt.Errorf("runtime error: FormatFloat precision must be >= 0, got %d", precisionResult.value.Int)
		}
		text := strconv.FormatFloat(valueResult.value.Float, 'f', int(precisionResult.value.Int), 64)
		return evalResult{value: Value{Kind: ValueString, Text: text + builtin.PrintUnitSuffix(valueResult.value.Dimension.String())}}, nil
	}
	if callee == "StringFrom" {
		if len(typeArguments) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: String.From requires exactly 1 type argument")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: String.From expects 1 argument")
		}
		valueResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if valueResult.hasError {
			return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
		}
		arg := typeArguments[0]
		if arg.IsArray || arg.Name != "" {
			return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<T> supports Int, Float, Bool, and String in M0")
		}
		switch arg.Name {
		case "Int":
			if valueResult.value.Kind != ValueInt {
				return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<Int> expects Int")
			}
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatInt(valueResult.value.Int, 10)}}, nil
		case "Float":
			if valueResult.value.Kind != ValueFloat {
				return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<Float> expects Float")
			}
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatFloat(valueResult.value.Float, 'g', -1, 64)}}, nil
		case "Bool":
			if valueResult.value.Kind != ValueBool {
				return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<Bool> expects Bool")
			}
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatBool(valueResult.value.Bool)}}, nil
		case "String":
			if valueResult.value.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<String> expects String")
			}
			return evalResult{value: valueResult.value}, nil
		default:
			return evalResult{}, fmt.Errorf("runtime invariant violation: String.From<T> supports Int, Float, Bool, and String in M0")
		}
	}
	if callee == "ToString" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		valueResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if valueResult.hasError {
			return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
		}
		switch valueResult.value.Kind {
		case ValueInt:
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatInt(valueResult.value.Int, 10)}}, nil
		case ValueFloat:
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatFloat(valueResult.value.Float, 'g', -1, 64)}}, nil
		case ValueBool:
			return evalResult{value: Value{Kind: ValueString, Text: strconv.FormatBool(valueResult.value.Bool)}}, nil
		default:
			return evalResult{}, fmt.Errorf("runtime invariant violation: ToString expects Int, Float, or Bool")
		}
	}
	if callee == "Float" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		valueResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if valueResult.hasError {
			return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
		}
		if valueResult.value.Kind != ValueInt {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Float expects Int")
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: float64(valueResult.value.Int), Dimension: valueResult.value.Dimension}}, nil
	}
	if callee == "Clamp01" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		valueResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if valueResult.hasError {
			return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
		}
		if valueResult.value.Kind != ValueFloat {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Clamp01 expects Float")
		}
		value := valueResult.value.Float
		if value < 0.0 {
			value = 0.0
		} else if value > 1.0 {
			value = 1.0
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: value}}, nil
	}
	if callee == "Contains" || callee == "StartsWith" || callee == "EndsWith" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 2 arguments", callee)
		}
		textResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if textResult.hasError {
			return evalResult{hasError: true, errorVal: textResult.errorVal}, nil
		}
		partResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if partResult.hasError {
			return evalResult{hasError: true, errorVal: partResult.errorVal}, nil
		}
		if textResult.value.Kind != ValueString || partResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects (String, String)", callee)
		}
		switch callee {
		case "Contains":
			return evalResult{value: Value{Kind: ValueBool, Bool: strings.Contains(textResult.value.Text, partResult.value.Text)}}, nil
		case "StartsWith":
			return evalResult{value: Value{Kind: ValueBool, Bool: strings.HasPrefix(textResult.value.Text, partResult.value.Text)}}, nil
		default:
			return evalResult{value: Value{Kind: ValueBool, Bool: strings.HasSuffix(textResult.value.Text, partResult.value.Text)}}, nil
		}
	}
	if callee == "Trim" || callee == "Lower" || callee == "Upper" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		textResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if textResult.hasError {
			return evalResult{hasError: true, errorVal: textResult.errorVal}, nil
		}
		if textResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects String argument", callee)
		}
		switch callee {
		case "Trim":
			return evalResult{value: Value{Kind: ValueString, Text: strings.TrimSpace(textResult.value.Text)}}, nil
		case "Lower":
			return evalResult{value: Value{Kind: ValueString, Text: strings.ToLower(textResult.value.Text)}}, nil
		default:
			return evalResult{value: Value{Kind: ValueString, Text: strings.ToUpper(textResult.value.Text)}}, nil
		}
	}
	if callee == "Join" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Join expects 2 arguments")
		}
		partsResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if partsResult.hasError {
			return evalResult{hasError: true, errorVal: partsResult.errorVal}, nil
		}
		sepResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if sepResult.hasError {
			return evalResult{hasError: true, errorVal: sepResult.errorVal}, nil
		}
		if partsResult.value.Kind != ValueArray || sepResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Join expects (String[], String)")
		}
		parts := make([]string, 0, len(partsResult.value.Array))
		for _, value := range partsResult.value.Array {
			if value.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: Join expects String[] as first argument")
			}
			parts = append(parts, value.Text)
		}
		return evalResult{value: Value{Kind: ValueString, Text: strings.Join(parts, sepResult.value.Text)}}, nil
	}
	if callee == "StringByteLength" || callee == "StringRuneCount" || callee == "StringTrim" || callee == "StringSplitLines" || callee == "StringEscapeJSON" || callee == "StringQuoteJSON" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		textResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if textResult.hasError {
			return evalResult{hasError: true, errorVal: textResult.errorVal}, nil
		}
		if textResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects String argument", callee)
		}
		switch callee {
		case "StringByteLength":
			return evalResult{value: Value{Kind: ValueInt, Int: int64(len(textResult.value.Text))}}, nil
		case "StringRuneCount":
			return evalResult{value: Value{Kind: ValueInt, Int: int64(utf8.RuneCountInString(textResult.value.Text))}}, nil
		case "StringTrim":
			return evalResult{value: Value{Kind: ValueString, Text: strings.TrimSpace(textResult.value.Text)}}, nil
		case "StringSplitLines":
			lines := splitLinesPreservingTerminal(strings.ReplaceAll(textResult.value.Text, "\r\n", "\n"))
			return wrapperStringArrayResult(lines), nil
		case "StringEscapeJSON":
			quoted := strconv.Quote(textResult.value.Text)
			return evalResult{value: Value{Kind: ValueString, Text: quoted[1 : len(quoted)-1]}}, nil
		default:
			return evalResult{value: Value{Kind: ValueString, Text: strconv.Quote(textResult.value.Text)}}, nil
		}
	}
	if callee == "StringContains" || callee == "StringStartsWith" || callee == "StringEndsWith" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 2 arguments", callee)
		}
		a, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		b, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if a.value.Kind != ValueString || b.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects (String, String)", callee)
		}
		switch callee {
		case "StringContains":
			return evalResult{value: Value{Kind: ValueBool, Bool: strings.Contains(a.value.Text, b.value.Text)}}, nil
		case "StringStartsWith":
			return evalResult{value: Value{Kind: ValueBool, Bool: strings.HasPrefix(a.value.Text, b.value.Text)}}, nil
		default:
			return evalResult{value: Value{Kind: ValueBool, Bool: strings.HasSuffix(a.value.Text, b.value.Text)}}, nil
		}
	}
	if callee == "StringConcat" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StringConcat expects 1 argument")
		}
		partsResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if partsResult.value.Kind != ValueArray {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StringConcat expects String[]")
		}
		parts := make([]string, 0, len(partsResult.value.Array))
		for _, v := range partsResult.value.Array {
			if v.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: StringConcat expects String[]")
			}
			parts = append(parts, v.Text)
		}
		return evalResult{value: Value{Kind: ValueString, Text: strings.Join(parts, "")}}, nil
	}
	if callee == "StringJoin" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StringJoin expects 2 arguments")
		}
		partsResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		sepResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if partsResult.value.Kind != ValueArray || sepResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StringJoin expects (String[], String)")
		}
		parts := make([]string, 0, len(partsResult.value.Array))
		for _, v := range partsResult.value.Array {
			if v.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: StringJoin expects String[] as first argument")
			}
			parts = append(parts, v.Text)
		}
		return evalResult{value: Value{Kind: ValueString, Text: strings.Join(parts, sepResult.value.Text)}}, nil
	}
	if callee == "StringReplaceAll" {
		if len(argumentExprs) != 3 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StringReplaceAll expects 3 arguments")
		}
		s, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		old, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		nw, err := i.evalExpr(env, pkgName, argumentExprs[2])
		if err != nil {
			return evalResult{}, err
		}
		if s.value.Kind != ValueString || old.value.Kind != ValueString || nw.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: StringReplaceAll expects (String, String, String)")
		}
		return evalResult{value: Value{Kind: ValueString, Text: strings.ReplaceAll(s.value.Text, old.value.Text, nw.value.Text)}}, nil
	}
	if callee == "MarkdownEscapeText" || callee == "MarkdownEscapeTableCell" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		textResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if textResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects String argument", callee)
		}
		if callee == "MarkdownEscapeText" {
			return evalResult{value: Value{Kind: ValueString, Text: markdownNormalizeInline(textResult.value.Text)}}, nil
		}
		return evalResult{value: Value{Kind: ValueString, Text: markdownEscapeTableCell(textResult.value.Text)}}, nil
	}
	if callee == "MarkdownH1" || callee == "MarkdownH2" || callee == "MarkdownH3" || callee == "MarkdownParagraph" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		textResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if textResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects String argument", callee)
		}
		text := markdownNormalizeInline(textResult.value.Text)
		prefix := ""
		switch callee {
		case "MarkdownH1":
			prefix = "# "
		case "MarkdownH2":
			prefix = "## "
		case "MarkdownH3":
			prefix = "### "
		}
		if callee == "MarkdownParagraph" {
			prefix = ""
		}
		return wrapperStringArrayResult([]string{prefix + text}), nil
	}
	if callee == "MarkdownBlank" || callee == "MarkdownHorizontalRule" {
		if len(argumentExprs) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 0 arguments", callee)
		}
		if callee == "MarkdownBlank" {
			return wrapperStringArrayResult([]string{""}), nil
		}
		return wrapperStringArrayResult([]string{"---"}), nil
	}
	if callee == "MarkdownBullets" || callee == "MarkdownNumbered" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
		}
		items, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if items.value.Kind != ValueArray {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects String[]", callee)
		}
		lines := make([]string, 0, len(items.value.Array))
		for idx, item := range items.value.Array {
			if item.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects String[]", callee)
			}
			prefix := "- "
			if callee == "MarkdownNumbered" {
				prefix = fmt.Sprintf("%d. ", idx+1)
			}
			lines = append(lines, prefix+markdownNormalizeInline(item.Text))
		}
		return wrapperStringArrayResult(lines), nil
	}
	if callee == "MarkdownCodeBlock" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownCodeBlock expects 2 arguments")
		}
		lang, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		body, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if lang.value.Kind != ValueString || body.value.Kind != ValueArray {
			return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownCodeBlock expects (String, String[])")
		}
		bodyLines := make([]string, 0, len(body.value.Array))
		for _, v := range body.value.Array {
			if v.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownCodeBlock expects (String, String[])")
			}
			bodyLines = append(bodyLines, v.Text)
		}
		fence := markdownCodeFence(lang.value.Text, bodyLines)
		lines := []string{fence + strings.TrimSpace(lang.value.Text)}
		lines = append(lines, bodyLines...)
		lines = append(lines, fence)
		return wrapperStringArrayResult(lines), nil
	}
	if callee == "MarkdownCallout" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownCallout expects 2 arguments")
		}
		kindResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		linesResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if kindResult.value.Kind != ValueString || linesResult.value.Kind != ValueArray {
			return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownCallout expects (String, String[])")
		}
		labelMap := map[string]string{"note": "Note", "info": "Info", "warning": "Warning", "danger": "Danger", "success": "Success"}
		label, ok := labelMap[kindResult.value.Text]
		if !ok {
			return evalResult{}, fmt.Errorf("runtime error: MarkdownCallout unsupported kind '%s' (supported: note, info, warning, danger, success)", kindResult.value.Text)
		}
		if len(linesResult.value.Array) == 0 {
			return wrapperStringArrayResult([]string{"> **" + label + ":**"}), nil
		}
		out := make([]string, 0, len(linesResult.value.Array))
		for idx, line := range linesResult.value.Array {
			if line.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownCallout expects (String, String[])")
			}
			normalized := markdownNormalizeInline(line.Text)
			if idx == 0 {
				if normalized == "" {
					out = append(out, "> **"+label+":**")
				} else {
					out = append(out, "> **"+label+":** "+normalized)
				}
				continue
			}
			if normalized == "" {
				out = append(out, ">")
			} else {
				out = append(out, "> "+normalized)
			}
		}
		return wrapperStringArrayResult(out), nil
	}
	if callee == "MarkdownImage" || callee == "MarkdownFigure" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 2 arguments", callee)
		}
		pathResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		captionResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if pathResult.value.Kind != ValueString || captionResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects (String, String)", callee)
		}
		alt := strings.ReplaceAll(markdownNormalizeInline(captionResult.value.Text), "]", "\\]")
		imageLine := "![" + alt + "](" + pathResult.value.Text + ")"
		if callee == "MarkdownImage" {
			return wrapperStringArrayResult([]string{imageLine}), nil
		}
		return wrapperStringArrayResult([]string{imageLine, "", "*Figure: " + markdownNormalizeInline(captionResult.value.Text) + "*"}), nil
	}
	if callee == "MarkdownReport" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownReport expects 1 argument")
		}
		blocks, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		out, err := markdownFlattenBlocks(blocks.value, "MarkdownReport")
		if err != nil {
			return evalResult{}, err
		}
		return wrapperStringArrayResult(out), nil
	}
	if callee == "MarkdownSection" || callee == "MarkdownSubsection" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 2 arguments", callee)
		}
		titleResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		blocksResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if titleResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects (String, String[][])", callee)
		}
		prefix := "## "
		if callee == "MarkdownSubsection" {
			prefix = "### "
		}
		out := []string{prefix + markdownNormalizeInline(titleResult.value.Text)}
		lines, err := markdownFlattenBlocks(blocksResult.value, callee)
		if err != nil {
			return evalResult{}, err
		}
		if len(lines) == 0 {
			return wrapperStringArrayResult(out), nil
		}
		out = append(out, "")
		out = append(out, lines...)
		return wrapperStringArrayResult(out), nil
	}
	if callee == "MarkdownTable" || callee == "MarkdownTableWithColumns" {
		if (callee == "MarkdownTable" && len(argumentExprs) != 1) || (callee == "MarkdownTableWithColumns" && len(argumentExprs) != 2) {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s has wrong arity", callee)
		}
		table, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if table.value.Kind != ValueRecord {
			return evalResult{}, fmt.Errorf("runtime error: %s expects record-of-string-columns", strings.TrimPrefix(callee, "Markdown"))
		}
		columns := append([]string{}, table.value.Record.FieldOrder...)
		if len(columns) == 0 {
			return evalResult{}, fmt.Errorf("runtime error: MarkdownTable requires at least one column")
		}
		if callee == "MarkdownTableWithColumns" {
			requested, err := i.evalExpr(env, pkgName, argumentExprs[1])
			if err != nil {
				return evalResult{}, err
			}
			if requested.value.Kind != ValueArray {
				return evalResult{}, fmt.Errorf("runtime error: MarkdownTableWithColumns expects String[] as second argument")
			}
			seen := map[string]struct{}{}
			columns = []string{}
			for _, c := range requested.value.Array {
				if c.Kind != ValueString {
					return evalResult{}, fmt.Errorf("runtime error: MarkdownTableWithColumns expects String[] as second argument")
				}
				name := c.Text
				if strings.TrimSpace(name) == "" {
					return evalResult{}, fmt.Errorf("runtime error: MarkdownTableWithColumns column names must be non-empty")
				}
				if _, ok := table.value.Record.Fields[name]; !ok {
					return evalResult{}, fmt.Errorf("runtime error: MarkdownTableWithColumns unknown column '%s'", name)
				}
				if _, dup := seen[name]; dup {
					return evalResult{}, fmt.Errorf("runtime error: MarkdownTableWithColumns duplicate requested column '%s'", name)
				}
				seen[name] = struct{}{}
				columns = append(columns, name)
			}
			if len(columns) == 0 {
				return evalResult{}, fmt.Errorf("runtime error: MarkdownTableWithColumns requires at least one requested column")
			}
		}
		rowCount := -1
		colArrays := make([][]string, 0, len(columns))
		for _, name := range columns {
			col, ok := table.value.Record.Fields[name]
			if !ok {
				return evalResult{}, fmt.Errorf("runtime error: MarkdownTable unknown column '%s'", name)
			}
			if col.Kind != ValueArray {
				return evalResult{}, fmt.Errorf("runtime error: Markdown table column '%s' must be String[]", name)
			}
			arr := make([]string, 0, len(col.Array))
			for _, v := range col.Array {
				if v.Kind != ValueString {
					return evalResult{}, fmt.Errorf("runtime error: Markdown table column '%s' must be String[]", name)
				}
				arr = append(arr, v.Text)
			}
			if rowCount == -1 {
				rowCount = len(arr)
			} else if rowCount != len(arr) {
				return evalResult{}, fmt.Errorf("runtime error: Markdown table columns must have equal lengths")
			}
			colArrays = append(colArrays, arr)
		}
		header := "|"
		sep := "|"
		for _, name := range columns {
			header += " " + markdownEscapeTableCell(name) + " |"
			sep += " --- |"
		}
		out := []string{header, sep}
		for r := 0; r < rowCount; r++ {
			line := "|"
			for c := 0; c < len(columns); c++ {
				line += " " + markdownEscapeTableCell(colArrays[c][r]) + " |"
			}
			out = append(out, line)
		}
		return wrapperStringArrayResult(out), nil
	}
	if callee == "MarkdownKeyValueTable" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownKeyValueTable expects 2 arguments")
		}
		keysResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		valuesResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if keysResult.value.Kind != ValueArray || valuesResult.value.Kind != ValueArray {
			return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownKeyValueTable expects (String[], String[])")
		}
		if len(keysResult.value.Array) != len(valuesResult.value.Array) {
			return evalResult{}, fmt.Errorf("runtime error: MarkdownKeyValueTable keys and values must have equal lengths")
		}
		out := []string{"| key | value |", "| --- | --- |"}
		for idx := range keysResult.value.Array {
			k := keysResult.value.Array[idx]
			v := valuesResult.value.Array[idx]
			if k.Kind != ValueString || v.Kind != ValueString {
				return evalResult{}, fmt.Errorf("runtime invariant violation: MarkdownKeyValueTable expects (String[], String[])")
			}
			out = append(out, "| "+markdownEscapeTableCell(k.Text)+" | "+markdownEscapeTableCell(v.Text)+" |")
		}
		return wrapperStringArrayResult(out), nil
	}
	if callee == "EinMul" || callee == "EinAdd" {
		if len(argumentExprs) != 6 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 6 arguments", callee)
		}
		leftResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if leftResult.hasError {
			return evalResult{hasError: true, errorVal: leftResult.errorVal}, nil
		}
		rightResult, err := i.evalExpr(env, pkgName, argumentExprs[3])
		if err != nil {
			return evalResult{}, err
		}
		if rightResult.hasError {
			return evalResult{hasError: true, errorVal: rightResult.errorVal}, nil
		}
		if leftResult.value.Kind != ValueMatrix || rightResult.value.Kind != ValueMatrix {
			return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects Matrix arguments in positions 1 and 4", callee)
		}
		leftLabels := make([]string, 2)
		rightLabels := make([]string, 2)
		for idx := 0; idx < 2; idx++ {
			indexResult, err := i.evalExpr(env, pkgName, argumentExprs[idx+1])
			if err != nil {
				return evalResult{}, err
			}
			if indexResult.hasError {
				return evalResult{hasError: true, errorVal: indexResult.errorVal}, nil
			}
			if indexResult.value.Kind != ValueIndex {
				return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects Index arguments in positions 2,3,5,6", callee)
			}
			leftLabels[idx] = indexResult.value.Text
		}
		for idx := 0; idx < 2; idx++ {
			indexResult, err := i.evalExpr(env, pkgName, argumentExprs[idx+4])
			if err != nil {
				return evalResult{}, err
			}
			if indexResult.hasError {
				return evalResult{hasError: true, errorVal: indexResult.errorVal}, nil
			}
			if indexResult.value.Kind != ValueIndex {
				return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects Index arguments in positions 2,3,5,6", callee)
			}
			rightLabels[idx] = indexResult.value.Text
		}
		result, _, err := evalEinsteinBinaryMatrices(callee, leftResult.value, leftLabels, rightResult.value, rightLabels)
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: result}, nil
	}
	if callee == "Trace" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Trace expects 1 argument")
		}
		matrixResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if matrixResult.hasError {
			return evalResult{hasError: true, errorVal: matrixResult.errorVal}, nil
		}
		if isRepresentationalFieldValue(matrixResult.value) {
			operandCopy := cloneValue(matrixResult.value)
			return evalResult{value: Value{Kind: ValueDiffOp, DiffOp: DifferentialOpValue{Operator: "Trace", Operand: &operandCopy}}}, nil
		}
		if matrixResult.value.Kind != ValueMatrix {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Trace expects Matrix argument")
		}
		rows := matrixResult.value.Matrix.Rows
		cols := matrixResult.value.Matrix.Cols
		if rows != cols {
			return evalResult{}, fmt.Errorf("runtime error: Trace requires square matrix, got %dx%d", rows, cols)
		}
		if rows == 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Trace requires non-empty matrix")
		}
		sum := matrixResult.value.Matrix.Elements[0]
		for idx := 1; idx < rows; idx++ {
			next := matrixResult.value.Matrix.Elements[idx*cols+idx]
			sum, err = evalBinaryExpr("+", sum, next)
			if err != nil {
				return evalResult{}, err
			}
		}
		return evalResult{value: sum}, nil
	}
	if callee == "Grad" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Grad expects 1 argument")
		}
		operand, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if operand.hasError {
			return evalResult{hasError: true, errorVal: operand.errorVal}, nil
		}
		if !(isNumericValue(operand.value) || operand.value.Kind == ValueVector) || operand.value.Kind == ValueArray || operand.value.Kind == ValueMatrix {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Grad expects numeric Scalar or Vector argument")
		}
		operandCopy := operand.value
		return evalResult{value: Value{Kind: ValueDiffOp, DiffOp: DifferentialOpValue{Operator: "Grad", Operand: &operandCopy}}}, nil
	}
	if callee == "Div" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Div expects 1 argument")
		}
		operand, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if operand.hasError {
			return evalResult{hasError: true, errorVal: operand.errorVal}, nil
		}
		if !(operand.value.Kind == ValueVector || operand.value.Kind == ValueMatrix || isRepresentationalFieldValue(operand.value)) {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Div expects numeric Vector or Matrix argument")
		}
		operandCopy := operand.value
		return evalResult{value: Value{Kind: ValueDiffOp, DiffOp: DifferentialOpValue{Operator: "Div", Operand: &operandCopy}}}, nil
	}
	if callee == "SymGrad" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: SymGrad expects 1 argument")
		}
		operand, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if operand.hasError {
			return evalResult{hasError: true, errorVal: operand.errorVal}, nil
		}
		if operand.value.Kind != ValueVector {
			return evalResult{}, fmt.Errorf("runtime invariant violation: SymGrad expects numeric Vector argument")
		}
		operandCopy := operand.value
		return evalResult{value: Value{Kind: ValueDiffOp, DiffOp: DifferentialOpValue{Operator: "SymGrad", Operand: &operandCopy}}}, nil
	}
	if callee == "Idx" {
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Idx expects 1 argument")
		}
		nameResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if nameResult.hasError {
			return evalResult{hasError: true, errorVal: nameResult.errorVal}, nil
		}
		if nameResult.value.Kind != ValueString {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Idx expects String argument")
		}
		if strings.TrimSpace(nameResult.value.Text) == "" {
			return evalResult{}, fmt.Errorf("runtime error: Idx requires non-empty index name")
		}
		return evalResult{value: Value{Kind: ValueIndex, Text: nameResult.value.Text}}, nil
	}
	if callee == "Vector.tabulate" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Vector.tabulate expects 2 arguments")
		}
		lengthResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if lengthResult.hasError {
			return evalResult{hasError: true, errorVal: lengthResult.errorVal}, nil
		}
		if lengthResult.value.Kind != ValueInt || !lengthResult.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Vector.tabulate expects Int length")
		}
		if lengthResult.value.Int < 0 {
			return evalResult{}, fmt.Errorf("runtime error: Vector.tabulate length must be non-negative")
		}
		callbackResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if callbackResult.hasError {
			return evalResult{hasError: true, errorVal: callbackResult.errorVal}, nil
		}
		if callbackResult.value.Kind != ValueFunc {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Vector.tabulate expects callback function")
		}
		length := int(lengthResult.value.Int)
		elements := make([]Value, length)
		for index := 0; index < length; index++ {
			callResult, err := i.invokeFunctionValue(callbackResult.value.Function, pkgName, []Value{{Kind: ValueInt, Int: int64(index)}})
			if err != nil {
				return evalResult{}, err
			}
			if callResult.hasError {
				return evalResult{hasError: true, errorVal: callResult.errorVal}, nil
			}
			elements[index] = callResult.value
		}
		return evalResult{value: Value{Kind: ValueVector, Vector: elements}}, nil
	}
	if callee == "Matrix.tabulate" {
		if len(argumentExprs) != 3 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.tabulate expects 3 arguments")
		}
		rowsResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if rowsResult.hasError {
			return evalResult{hasError: true, errorVal: rowsResult.errorVal}, nil
		}
		colsResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if colsResult.hasError {
			return evalResult{hasError: true, errorVal: colsResult.errorVal}, nil
		}
		if rowsResult.value.Kind != ValueInt || colsResult.value.Kind != ValueInt || !rowsResult.value.Dimension.IsDimensionless() || !colsResult.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.tabulate expects Int dimensions")
		}
		if rowsResult.value.Int < 0 || colsResult.value.Int < 0 {
			return evalResult{}, fmt.Errorf("runtime error: Matrix.tabulate dimensions must be non-negative")
		}
		callbackResult, err := i.evalExpr(env, pkgName, argumentExprs[2])
		if err != nil {
			return evalResult{}, err
		}
		if callbackResult.hasError {
			return evalResult{hasError: true, errorVal: callbackResult.errorVal}, nil
		}
		if callbackResult.value.Kind != ValueFunc {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.tabulate expects callback function")
		}
		rows := int(rowsResult.value.Int)
		cols := int(colsResult.value.Int)
		elements := make([]Value, rows*cols)
		for r := 0; r < rows; r++ {
			for cIdx := 0; cIdx < cols; cIdx++ {
				callResult, err := i.invokeFunctionValue(callbackResult.value.Function, pkgName, []Value{
					{Kind: ValueInt, Int: int64(r)},
					{Kind: ValueInt, Int: int64(cIdx)},
				})
				if err != nil {
					return evalResult{}, err
				}
				if callResult.hasError {
					return evalResult{hasError: true, errorVal: callResult.errorVal}, nil
				}
				elements[r*cols+cIdx] = callResult.value
			}
		}
		return evalResult{value: Value{Kind: ValueMatrix, Matrix: MatrixValue{Rows: rows, Cols: cols, Elements: elements}}}, nil
	}
	if callee == "Matrix.zeros" {
		if len(typeArguments) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.zeros expects 1 type argument")
		}
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.zeros expects 2 arguments")
		}
		rowsResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if rowsResult.hasError {
			return evalResult{hasError: true, errorVal: rowsResult.errorVal}, nil
		}
		colsResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if colsResult.hasError {
			return evalResult{hasError: true, errorVal: colsResult.errorVal}, nil
		}
		if rowsResult.value.Kind != ValueInt || colsResult.value.Kind != ValueInt || !rowsResult.value.Dimension.IsDimensionless() || !colsResult.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.zeros expects Int dimensions")
		}
		if rowsResult.value.Int < 0 || colsResult.value.Int < 0 {
			return evalResult{}, fmt.Errorf("runtime error: Matrix.zeros dimensions must be non-negative")
		}
		zero := Value{Kind: ValueInt, Int: 0}
		if typeArguments[0].Name == "Float" {
			zero = Value{Kind: ValueFloat, Float: 0.0}
		}
		rows := int(rowsResult.value.Int)
		cols := int(colsResult.value.Int)
		elements := make([]Value, rows*cols)
		for idx := range elements {
			elements[idx] = cloneValue(zero)
		}
		return evalResult{value: Value{Kind: ValueMatrix, Matrix: MatrixValue{Rows: rows, Cols: cols, Elements: elements}}}, nil
	}
	if callee == "Matrix.fill" {
		if len(argumentExprs) != 3 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.fill expects 3 arguments")
		}
		rowsResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if rowsResult.hasError {
			return evalResult{hasError: true, errorVal: rowsResult.errorVal}, nil
		}
		colsResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if colsResult.hasError {
			return evalResult{hasError: true, errorVal: colsResult.errorVal}, nil
		}
		valueResult, err := i.evalExpr(env, pkgName, argumentExprs[2])
		if err != nil {
			return evalResult{}, err
		}
		if valueResult.hasError {
			return evalResult{hasError: true, errorVal: valueResult.errorVal}, nil
		}
		if rowsResult.value.Kind != ValueInt || colsResult.value.Kind != ValueInt || !rowsResult.value.Dimension.IsDimensionless() || !colsResult.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.fill expects Int dimensions")
		}
		if rowsResult.value.Int < 0 || colsResult.value.Int < 0 {
			return evalResult{}, fmt.Errorf("runtime error: Matrix.fill dimensions must be non-negative")
		}
		rows := int(rowsResult.value.Int)
		cols := int(colsResult.value.Int)
		elements := make([]Value, rows*cols)
		for idx := range elements {
			elements[idx] = cloneValue(valueResult.value)
		}
		return evalResult{value: Value{Kind: ValueMatrix, Matrix: MatrixValue{Rows: rows, Cols: cols, Elements: elements}}}, nil
	}
	if callee == "PrometheusMatMul" {
		if len(typeArguments) != 0 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: PrometheusMatMul does not accept type arguments")
		}
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: PrometheusMatMul expects 2 arguments")
		}
		leftResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if leftResult.hasError {
			return evalResult{hasError: true, errorVal: leftResult.errorVal}, nil
		}
		rightResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if rightResult.hasError {
			return evalResult{hasError: true, errorVal: rightResult.errorVal}, nil
		}
		if leftResult.value.Kind != ValueMatrix || rightResult.value.Kind != ValueMatrix {
			return evalResult{}, fmt.Errorf("runtime invariant violation: PrometheusMatMul expects matrix arguments")
		}
		var out Value
		if i.inPrometheus {
			out, err = strictPrometheusMatMul(leftResult.value, rightResult.value)
		} else {
			out, err = evalMatrixMultiply(leftResult.value, rightResult.value)
		}
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: out}, nil
	}

	if callee == "Matrix.identity" {
		if len(typeArguments) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.identity expects 1 type argument")
		}
		if len(argumentExprs) != 1 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.identity expects 1 argument")
		}
		sizeResult, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if sizeResult.hasError {
			return evalResult{hasError: true, errorVal: sizeResult.errorVal}, nil
		}
		if sizeResult.value.Kind != ValueInt || !sizeResult.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Matrix.identity expects Int dimension")
		}
		if sizeResult.value.Int < 0 {
			return evalResult{}, fmt.Errorf("runtime error: Matrix.identity dimension must be non-negative")
		}
		n := int(sizeResult.value.Int)
		elements := make([]Value, n*n)
		zero := Value{Kind: ValueInt, Int: 0}
		one := Value{Kind: ValueInt, Int: 1}
		if typeArguments[0].Name == "Float" {
			zero = Value{Kind: ValueFloat, Float: 0.0}
			one = Value{Kind: ValueFloat, Float: 1.0}
		}
		for r := 0; r < n; r++ {
			for cIdx := 0; cIdx < n; cIdx++ {
				if r == cIdx {
					elements[r*n+cIdx] = cloneValue(one)
				} else {
					elements[r*n+cIdx] = cloneValue(zero)
				}
			}
		}
		return evalResult{value: Value{Kind: ValueMatrix, Matrix: MatrixValue{Rows: n, Cols: n, Elements: elements}}}, nil
	}

	if callee == "Pow" {
		if len(argumentExprs) != 2 {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Pow expects 2 arguments")
		}
		base, err := i.evalExpr(env, pkgName, argumentExprs[0])
		if err != nil {
			return evalResult{}, err
		}
		if base.hasError {
			return evalResult{hasError: true, errorVal: base.errorVal}, nil
		}
		exponent, err := i.evalExpr(env, pkgName, argumentExprs[1])
		if err != nil {
			return evalResult{}, err
		}
		if exponent.hasError {
			return evalResult{hasError: true, errorVal: exponent.errorVal}, nil
		}
		if !base.value.Dimension.IsDimensionless() || !exponent.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Pow requires dimensionless input")
		}
		baseValue, err := numericValueAsFloat(base.value, "Pow")
		if err != nil {
			return evalResult{}, err
		}
		exponentValue, err := numericValueAsFloat(exponent.value, "Pow")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Pow(baseValue, exponentValue)}}, nil
	}
	if len(argumentExprs) != 1 {
		return evalResult{}, fmt.Errorf("runtime invariant violation: %s expects 1 argument", callee)
	}

	expr := argumentExprs[0]
	if builtin.IsPrintCollection(callee) {
		expr = builtin.PrintCollectionArgument(expr)
	}
	argument, err := i.evalExpr(env, pkgName, expr)
	if err != nil {
		return evalResult{}, err
	}
	if argument.hasError {
		return evalResult{hasError: true, errorVal: argument.errorVal}, nil
	}

	switch callee {
	case builtin.PrintPart:
		return evalResult{value: Value{Kind: ValueString, Text: argument.value.String()}}, nil
	case "Print.Line", "Print.CsvRow":
		if err := i.writePrintCollection(callee, argument.value); err != nil {
			return evalResult{}, fmt.Errorf("runtime error: write stdout: %w", err)
		}
		return evalResult{value: Value{Kind: ValueInt, Int: 0}}, nil
	case "Print":
		_, writeErr := fmt.Fprintln(i.stdout, argument.value.String())
		if writeErr != nil {
			return evalResult{}, fmt.Errorf("runtime error: write stdout: %w", writeErr)
		}
		return evalResult{value: Value{Kind: ValueInt, Int: 0}}, nil
	case "Len":
		if argument.value.Kind == ValueString {
			return evalResult{value: Value{Kind: ValueInt, Int: int64(len(argument.value.Text))}}, nil
		}
		if argument.value.Kind == ValueBytes {
			return evalResult{value: Value{Kind: ValueInt, Int: int64(len(argument.value.Bytes))}}, nil
		}
		if argument.value.Kind == ValueArray {
			return evalResult{value: Value{Kind: ValueInt, Int: int64(len(argument.value.Array))}}, nil
		}
		if argument.value.Kind == ValueVector {
			return evalResult{value: Value{Kind: ValueInt, Int: int64(len(argument.value.Vector))}}, nil
		}
		if argument.value.Kind == ValueRecord {
			tableDecl, _, ok := i.lookupRecordDecl(pkgName, argument.value.Record.TypeName)
			if ok && tableDecl.IsTable && len(tableDecl.Fields) > 0 {
				return evalResult{value: Value{Kind: ValueInt, Int: int64(len(argument.value.Record.Fields[tableDecl.Fields[0].Name].Array))}}, nil
			}
		}
		return evalResult{}, fmt.Errorf("runtime invariant violation: Len expects String, Bytes, Array, Vector, or record table, got %s", argument.value.Kind)
	case "Abs":
		switch argument.value.Kind {
		case ValueInt:
			value := argument.value.Int
			if value < 0 {
				value = -value
			}
			return evalResult{value: Value{Kind: ValueInt, Int: value, Dimension: argument.value.Dimension}}, nil
		case ValueFloat:
			return evalResult{value: Value{Kind: ValueFloat, Float: math.Abs(argument.value.Float), Dimension: argument.value.Dimension}}, nil
		case ValueComplex:
			return evalResult{value: Value{Kind: ValueFloat, Float: cmplx.Abs(argument.value.Complex)}}, nil
		default:
			return evalResult{}, fmt.Errorf("runtime invariant violation: Abs expects Int, Float, or Complex, got %s", argument.value.Kind)
		}
	case "Real":
		if argument.value.Kind != ValueComplex {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Real expects Complex, got %s", argument.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: real(argument.value.Complex)}}, nil
	case "Imag":
		if argument.value.Kind != ValueComplex {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Imag expects Complex, got %s", argument.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: imag(argument.value.Complex)}}, nil
	case "Arg":
		if argument.value.Kind != ValueComplex {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Arg expects Complex, got %s", argument.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Atan2(imag(argument.value.Complex), real(argument.value.Complex))}}, nil
	case "Conj":
		if argument.value.Kind != ValueComplex {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Conj expects Complex, got %s", argument.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueComplex, Complex: cmplx.Conj(argument.value.Complex)}}, nil
	case "Sqrt":
		if !argument.value.Dimension.CanSqrt() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Sqrt requires even dimension exponents")
		}
		value, err := numericValueAsFloat(argument.value, "Sqrt")
		if err != nil {
			return evalResult{}, err
		}
		if value < 0 {
			return evalResult{}, fmt.Errorf("runtime error: Sqrt expects non-negative input, got %s", argument.value.String())
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Sqrt(value), Dimension: argument.value.Dimension.Sqrt()}}, nil
	case "Sin":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Sin requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Sin")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Sin(value)}}, nil
	case "Cos":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Cos requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Cos")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Cos(value)}}, nil
	case "Tan":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Tan requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Tan")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Tan(value)}}, nil
	case "Asin":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Asin requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Asin")
		if err != nil {
			return evalResult{}, err
		}
		if value < -1 || value > 1 {
			return evalResult{}, fmt.Errorf("runtime error: Asin expects input in [-1, 1], got %s", argument.value.String())
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Asin(value)}}, nil
	case "Acos":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Acos requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Acos")
		if err != nil {
			return evalResult{}, err
		}
		if value < -1 || value > 1 {
			return evalResult{}, fmt.Errorf("runtime error: Acos expects input in [-1, 1], got %s", argument.value.String())
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Acos(value)}}, nil
	case "Atan":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Atan requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Atan")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Atan(value)}}, nil
	case "Exp":
		if argument.value.Kind == ValueComplex {
			return evalResult{value: Value{Kind: ValueComplex, Complex: cmplx.Exp(argument.value.Complex)}}, nil
		}
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Exp requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Exp")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Exp(value)}}, nil
	case "Sinh":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Sinh requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Sinh")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Sinh(value)}}, nil
	case "Cosh":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Cosh requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Cosh")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Cosh(value)}}, nil
	case "Tanh":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Tanh requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Tanh")
		if err != nil {
			return evalResult{}, err
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Tanh(value)}}, nil
	case "Ln":
		if argument.value.Kind == ValueComplex {
			return evalResult{value: Value{Kind: ValueComplex, Complex: cmplx.Log(argument.value.Complex)}}, nil
		}
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Ln requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Ln")
		if err != nil {
			return evalResult{}, err
		}
		if value <= 0 {
			return evalResult{}, fmt.Errorf("runtime error: Ln expects positive input, got %s", argument.value.String())
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Log(value)}}, nil
	case "Log10":
		if !argument.value.Dimension.IsDimensionless() {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Log10 requires dimensionless input")
		}
		value, err := numericValueAsFloat(argument.value, "Log10")
		if err != nil {
			return evalResult{}, err
		}
		if value <= 0 {
			return evalResult{}, fmt.Errorf("runtime error: Log10 expects positive input, got %s", argument.value.String())
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: math.Log10(value)}}, nil
	case "FloorToInt":
		if argument.value.Kind != ValueFloat {
			return evalResult{}, fmt.Errorf("runtime invariant violation: FloorToInt expects Float, got %s", argument.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueInt, Int: int64(math.Floor(argument.value.Float))}}, nil
	case "CeilToInt":
		if argument.value.Kind != ValueFloat {
			return evalResult{}, fmt.Errorf("runtime invariant violation: CeilToInt expects Float, got %s", argument.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueInt, Int: int64(math.Ceil(argument.value.Float))}}, nil
	case "RoundToInt":
		if argument.value.Kind != ValueFloat {
			return evalResult{}, fmt.Errorf("runtime invariant violation: RoundToInt expects Float, got %s", argument.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueInt, Int: int64(math.Round(argument.value.Float))}}, nil
	case "BaseValue", "BaseUnit":
		if argument.value.Kind != ValueFloat {
			return evalResult{}, fmt.Errorf("runtime invariant violation: BaseValue expects Float, got %s", argument.value.Kind)
		}
		return evalResult{value: Value{Kind: ValueFloat, Float: argument.value.Float}}, nil
	default:
		return evalResult{}, fmt.Errorf("runtime invariant violation: unsupported built-in function %s", callee)
	}
}

func (i interpreter) evalLoadOctagonBuiltinCallExpr(env *environment, pkgName string, typeArguments []ast.TypeRef, argumentExprs []ast.Expr) (evalResult, error) {
	if len(typeArguments) != 1 {
		return evalResult{}, fmt.Errorf("runtime invariant violation: LoadOctagon expects 1 type argument")
	}
	if len(argumentExprs) != 1 {
		return evalResult{}, fmt.Errorf("runtime invariant violation: LoadOctagon expects 1 argument")
	}
	pathValue, err := i.evalExpr(env, pkgName, argumentExprs[0])
	if err != nil {
		return evalResult{}, err
	}
	if pathValue.hasError {
		return evalResult{hasError: true, errorVal: pathValue.errorVal}, nil
	}
	if pathValue.value.Kind != ValueString {
		return evalResult{}, fmt.Errorf("runtime invariant violation: LoadOctagon expects String path argument")
	}

	rawValue, err := octagon.Load(pathValue.value.Text)
	if err != nil {
		return evalResult{hasError: true, errorVal: Value{Kind: ValueError, Error: ErrorValue{Message: fmt.Sprintf("LoadOctagon %s: %v", pathValue.value.Text, err)}}}, nil
	}
	typedValue, err := i.materializeOctagonValue(pkgName, typeArguments[0], rawValue)
	if err != nil {
		return evalResult{hasError: true, errorVal: Value{Kind: ValueError, Error: ErrorValue{Message: fmt.Sprintf("LoadOctagon %s: %v", pathValue.value.Text, err)}}}, nil
	}
	return evalResult{value: typedValue}, nil
}

func (i *interpreter) workbookByHandle(handle int64) (*xlsxWorkbook, error) {
	return i.workbooks.get(handle)
}

func xlsxWrapperBuiltins() map[string]wrapperBuiltinHandler {
	return map[string]wrapperBuiltinHandler{
		"XlsxCreateWorkbook": (*interpreter).evalXlsxCreateWorkbookBuiltin,
		"XlsxAddSheet":       (*interpreter).evalXlsxAddSheetBuiltin,
		"XlsxSetCellString":  (*interpreter).evalXlsxSetCellStringBuiltin,
		"XlsxSetCellFloat":   (*interpreter).evalXlsxSetCellFloatBuiltin,
		"XlsxSaveWorkbook":   (*interpreter).evalXlsxSaveWorkbookBuiltin,
	}
}

func (i *interpreter) evalXlsxCreateWorkbookBuiltin(_ *environment, _ string, callee string, argumentExprs []ast.Expr) (evalResult, error) {
	call := newWrapperCall(i, nil, "", callee, argumentExprs)
	if err := call.expectArity(0); err != nil {
		return evalResult{}, err
	}
	file := excelize.NewFile()
	file.DeleteSheet("Sheet1")
	handle := i.workbooks.allocate(&xlsxWorkbook{file: file})
	return wrapperIntResult(handle), nil
}

func (i *interpreter) evalXlsxAddSheetBuiltin(env *environment, pkgName string, callee string, argumentExprs []ast.Expr) (evalResult, error) {
	call := newWrapperCall(i, env, pkgName, callee, argumentExprs)
	if err := call.expectArity(2); err != nil {
		return evalResult{}, err
	}
	workbook, sheetName, errResult, err := i.evalWorkbookAndSheetArgs(call, 0, 1)
	if err != nil {
		return evalResult{}, err
	}
	if errResult != nil {
		return *errResult, nil
	}
	sheetIndex, sheetErr := workbook.file.GetSheetIndex(sheetName)
	if sheetErr != nil {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorBackendFailure, "%v", sheetErr)), nil
	}
	if sheetIndex != -1 {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorConflict, "sheet %q already exists", sheetName)), nil
	}
	if _, err := workbook.file.NewSheet(sheetName); err != nil {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorBackendFailure, "%v", err)), nil
	}
	return wrapperIntResult(0), nil
}

func (i *interpreter) evalXlsxSetCellStringBuiltin(env *environment, pkgName string, callee string, argumentExprs []ast.Expr) (evalResult, error) {
	call := newWrapperCall(i, env, pkgName, callee, argumentExprs)
	if err := call.expectArity(4); err != nil {
		return evalResult{}, err
	}
	workbook, sheetName, cell, errResult, err := i.evalWorkbookSheetCellArgs(call, 0, 1, 2)
	if err != nil {
		return evalResult{}, err
	}
	if errResult != nil {
		return *errResult, nil
	}
	value, valueErrResult, err := call.stringArg(3)
	if err != nil {
		return evalResult{}, err
	}
	if valueErrResult != nil {
		return *valueErrResult, nil
	}
	sheetIndex, sheetErr := workbook.file.GetSheetIndex(sheetName)
	if sheetErr != nil {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorBackendFailure, "%v", sheetErr)), nil
	}
	if sheetIndex == -1 {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorNotFound, "unknown sheet %q", sheetName)), nil
	}
	if err := workbook.file.SetCellStr(sheetName, cell, value); err != nil {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorBackendFailure, "%v", err)), nil
	}
	return wrapperIntResult(0), nil
}

func (i *interpreter) evalXlsxSetCellFloatBuiltin(env *environment, pkgName string, callee string, argumentExprs []ast.Expr) (evalResult, error) {
	call := newWrapperCall(i, env, pkgName, callee, argumentExprs)
	if err := call.expectArity(4); err != nil {
		return evalResult{}, err
	}
	workbook, sheetName, cell, errResult, err := i.evalWorkbookSheetCellArgs(call, 0, 1, 2)
	if err != nil {
		return evalResult{}, err
	}
	if errResult != nil {
		return *errResult, nil
	}
	floatValue, valueErrResult, err := call.floatArg(3)
	if err != nil {
		return evalResult{}, err
	}
	if valueErrResult != nil {
		return *valueErrResult, nil
	}
	sheetIndex, sheetErr := workbook.file.GetSheetIndex(sheetName)
	if sheetErr != nil {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorBackendFailure, "%v", sheetErr)), nil
	}
	if sheetIndex == -1 {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorNotFound, "unknown sheet %q", sheetName)), nil
	}
	if err := workbook.file.SetCellFloat(sheetName, cell, floatValue, -1, 64); err != nil {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorBackendFailure, "%v", err)), nil
	}
	return wrapperIntResult(0), nil
}

func (i *interpreter) evalXlsxSaveWorkbookBuiltin(env *environment, pkgName string, callee string, argumentExprs []ast.Expr) (evalResult, error) {
	call := newWrapperCall(i, env, pkgName, callee, argumentExprs)
	if err := call.expectArity(2); err != nil {
		return evalResult{}, err
	}
	workbook, path, errResult, err := i.evalWorkbookAndSheetArgs(call, 0, 1)
	if err != nil {
		return evalResult{}, err
	}
	if errResult != nil {
		return *errResult, nil
	}
	if !strings.HasSuffix(path, ".xlsx") {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorInvalidArgument, "path must end with .xlsx")), nil
	}
	if len(workbook.file.GetSheetList()) == 0 {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorInvalidData, "workbook has no sheets")), nil
	}
	if err := workbook.file.SaveAs(path); err != nil {
		return wrapperErrorResult(callee, wrapperErrorf(wrapperErrorBackendFailure, "%s: %v", path, err)), nil
	}
	return wrapperIntResult(0), nil
}

func (i *interpreter) evalWorkbookAndSheetArgs(call wrapperCall, workbookArgIndex int, sheetArgIndex int) (*xlsxWorkbook, string, *evalResult, error) {
	workbookHandle, errResult, err := call.intArg(workbookArgIndex)
	if err != nil {
		return nil, "", nil, err
	}
	if errResult != nil {
		return nil, "", errResult, nil
	}
	workbook, err := i.workbookByHandle(workbookHandle)
	if err != nil {
		errResult := wrapperErrorResult(call.callee, err)
		return nil, "", &errResult, nil
	}
	sheetName, errResult, err := call.stringArg(sheetArgIndex)
	if err != nil {
		return nil, "", nil, err
	}
	if errResult != nil {
		return nil, "", errResult, nil
	}
	return workbook, sheetName, nil, nil
}

func (i *interpreter) evalWorkbookSheetCellArgs(call wrapperCall, workbookArgIndex int, sheetArgIndex int, cellArgIndex int) (*xlsxWorkbook, string, string, *evalResult, error) {
	workbook, sheetName, errResult, err := i.evalWorkbookAndSheetArgs(call, workbookArgIndex, sheetArgIndex)
	if err != nil || errResult != nil {
		return nil, "", "", errResult, err
	}
	cellValue, errResult, err := call.stringArg(cellArgIndex)
	if err != nil {
		return nil, "", "", nil, err
	}
	if errResult != nil {
		return nil, "", "", errResult, nil
	}
	return workbook, sheetName, cellValue, nil, nil
}

func (i interpreter) evalArrayCrossSectionBuiltinCallExpr(env *environment, pkgName string, argumentExprs []ast.Expr) (evalResult, error) {
	if len(argumentExprs) != 2 {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Array.CrossSection expects 2 arguments")
	}

	array, err := i.evalExpr(env, pkgName, argumentExprs[0])
	if err != nil {
		return evalResult{}, err
	}
	if array.hasError {
		return evalResult{hasError: true, errorVal: array.errorVal}, nil
	}
	if array.value.Kind != ValueArray {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Array.CrossSection expects Array as first argument, got %s", array.value.Kind)
	}

	rangeResult, err := i.evalExpr(env, pkgName, argumentExprs[1])
	if err != nil {
		return evalResult{}, err
	}
	if rangeResult.hasError {
		return evalResult{hasError: true, errorVal: rangeResult.errorVal}, nil
	}
	if rangeResult.value.Kind != ValueRange {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Array.CrossSection expects Range as second argument, got %s", rangeResult.value.Kind)
	}

	length := int64(len(array.value.Array))
	rangeValue := rangeResult.value.Range
	start := int64(0)
	if rangeValue.HasStart {
		start = rangeValue.Start
	}
	end := length
	if rangeValue.HasEnd {
		end = rangeValue.End
	}
	step := int64(1)
	if rangeValue.HasStep {
		step = rangeValue.Step
	}

	if step <= 0 {
		return evalResult{}, fmt.Errorf("runtime error: Array.CrossSection range step must be positive, got %d", step)
	}
	if start < 0 {
		return evalResult{}, fmt.Errorf("runtime error: Array.CrossSection range start must be >= 0, got %d", start)
	}
	if end < 0 {
		return evalResult{}, fmt.Errorf("runtime error: Array.CrossSection range end must be >= 0, got %d", end)
	}
	if start > length {
		return evalResult{}, fmt.Errorf("runtime error: Array.CrossSection range start %d exceeds array length %d", start, length)
	}
	if end > length {
		return evalResult{}, fmt.Errorf("runtime error: Array.CrossSection range end %d exceeds array length %d", end, length)
	}
	if start > end {
		return evalResult{}, fmt.Errorf("runtime error: Array.CrossSection range start %d must be <= end %d", start, end)
	}

	count := int64(0)
	if start < end {
		count = ((end - start - 1) / step) + 1
	}
	result := make([]Value, 0, int(count))
	for idx := start; idx < end; idx += step {
		result = append(result, array.value.Array[idx])
	}
	return evalResult{value: Value{Kind: ValueArray, Array: result}}, nil
}

func (i interpreter) evalArrayWhereBuiltinCallExpr(env *environment, pkgName string, argumentExprs []ast.Expr) (evalResult, error) {
	if len(argumentExprs) != 2 {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Array.Where expects 2 arguments")
	}

	array, err := i.evalExpr(env, pkgName, argumentExprs[0])
	if err != nil {
		return evalResult{}, err
	}
	if array.hasError {
		return evalResult{hasError: true, errorVal: array.errorVal}, nil
	}
	if array.value.Kind != ValueArray {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Array.Where expects Array as first argument, got %s", array.value.Kind)
	}

	mask, err := i.evalExpr(env, pkgName, argumentExprs[1])
	if err != nil {
		return evalResult{}, err
	}
	if mask.hasError {
		return evalResult{hasError: true, errorVal: mask.errorVal}, nil
	}
	if mask.value.Kind != ValueArray {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Array.Where expects Bool[] as second argument, got %s", mask.value.Kind)
	}
	if len(array.value.Array) != len(mask.value.Array) {
		return evalResult{}, fmt.Errorf("runtime error: Array.Where mask length must match values length")
	}

	result := make([]Value, 0, len(array.value.Array))
	for idx, keep := range mask.value.Array {
		if keep.Kind != ValueBool {
			return evalResult{}, fmt.Errorf("runtime invariant violation: Array.Where expects Bool[] mask element, got %s", keep.Kind)
		}
		if keep.Bool {
			result = append(result, cloneValue(array.value.Array[idx]))
		}
	}
	return evalResult{value: Value{Kind: ValueArray, Array: result}}, nil
}

func (i interpreter) evalAppendBuiltinCallExpr(env *environment, pkgName string, argumentExprs []ast.Expr) (evalResult, error) {
	if len(argumentExprs) != 2 {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Append expects 2 arguments")
	}

	array, err := i.evalExpr(env, pkgName, argumentExprs[0])
	if err != nil {
		return evalResult{}, err
	}
	if array.hasError {
		return evalResult{hasError: true, errorVal: array.errorVal}, nil
	}
	if array.value.Kind != ValueArray {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Append expects Array as first argument, got %s", array.value.Kind)
	}

	element, err := i.evalExpr(env, pkgName, argumentExprs[1])
	if err != nil {
		return evalResult{}, err
	}
	if element.hasError {
		return evalResult{hasError: true, errorVal: element.errorVal}, nil
	}

	if len(array.value.Array) > 0 && !sameValueType(array.value.Array[0], element.value) {
		return evalResult{}, fmt.Errorf("runtime invariant violation: Append element type mismatch: expected %s, got %s", valueTypeName(array.value.Array[0]), valueTypeName(element.value))
	}

	result := make([]Value, 0, len(array.value.Array)+1)
	for _, existing := range array.value.Array {
		result = append(result, cloneValue(existing))
	}
	result = append(result, cloneValue(element.value))
	return evalResult{value: Value{Kind: ValueArray, Array: result}}, nil
}

func (i interpreter) evalWriteOctagonBuiltinCallExpr(env *environment, pkgName string, argumentExprs []ast.Expr) (evalResult, error) {
	if len(argumentExprs) != 2 {
		return evalResult{}, fmt.Errorf("runtime invariant violation: WriteOctagon expects 2 arguments")
	}

	pathValue, err := i.evalExpr(env, pkgName, argumentExprs[0])
	if err != nil {
		return evalResult{}, err
	}
	if pathValue.hasError {
		return evalResult{hasError: true, errorVal: pathValue.errorVal}, nil
	}
	if pathValue.value.Kind != ValueString {
		return evalResult{}, fmt.Errorf("runtime invariant violation: WriteOctagon expects String path argument")
	}
	if !strings.HasSuffix(pathValue.value.Text, ".octagon") {
		return evalResult{}, fmt.Errorf("runtime error: WriteOctagon path must end with .octagon")
	}

	contentValue, err := i.evalExpr(env, pkgName, argumentExprs[1])
	if err != nil {
		return evalResult{}, err
	}
	if contentValue.hasError {
		return evalResult{hasError: true, errorVal: contentValue.errorVal}, nil
	}

	logicalPath := attributedOutputPath(pathValue.value.Text)
	actualPath := logicalPath
	if i.artifactCapability != nil {
		var stageErr error
		actualPath, stageErr = i.artifactCapability.StageArtifactOutput(ArtifactOutputRequest{Path: logicalPath, Package: i.artifactPackage, Function: i.currentFunctionName, SourcePath: i.artifactSourcePath, Kind: "octagon"})
		if stageErr != nil {
			return evalResult{}, fmt.Errorf("runtime error: %w", stageErr)
		}
	}
	if err := writeOctagonPath(actualPath, contentValue.value); err != nil {
		return evalResult{}, fmt.Errorf("runtime error: %w", err)
	}
	i.recordArtifactWrite(logicalPath)
	return evalResult{value: Value{Kind: ValueInt, Int: 0}}, nil
}

func (i *interpreter) recordArtifactWrite(path string) {
	if i.artifactWriteRecorder != nil {
		i.artifactWriteRecorder(ArtifactWriteEvent{Function: i.currentFunctionName, SourcePath: i.artifactSourcePath, Path: path})
	}
}

func numericValueAsFloat(value Value, functionName string) (float64, error) {
	switch value.Kind {
	case ValueInt:
		return float64(value.Int), nil
	case ValueFloat:
		return value.Float, nil
	default:
		return 0, fmt.Errorf("runtime invariant violation: %s expects Int or Float, got %s", functionName, value.Kind)
	}
}

func isNumericValue(value Value) bool {
	return value.Kind == ValueInt || value.Kind == ValueFloat || value.Kind == ValueComplex
}

func flowStateHistoryValue(instance *FlowRuntimeInstance) Value {
	history := make([]Value, 0, len(instance.StateHistory))
	for _, state := range instance.StateHistory {
		history = append(history, Value{Kind: ValueString, Text: state})
	}
	return Value{Kind: ValueArray, Array: history}
}

func flowBoardSnapshotValue(instance *FlowRuntimeInstance) (Value, bool) {
	boardBinding, ok := instance.RootEnv.lookup("board")
	if !ok || boardBinding.value.Kind != ValueRecord {
		return Value{}, false
	}
	board := boardBinding.value
	fields := make(map[string]Value, len(board.Record.Fields))
	order := make([]string, 0, len(board.Record.FieldOrder))
	for _, name := range board.Record.FieldOrder {
		fields[name] = cloneValue(board.Record.Fields[name])
		order = append(order, name)
	}
	return Value{Kind: ValueRecord, Record: RecordValue{TypeName: instance.Decl.Name + "BoardSnapshot", Fields: fields, FieldOrder: order}}, true
}

func (i interpreter) evalForLoopRange(env *environment, pkgName string, node ast.ForStmt) (RangeValue, error) {
	rangeExpr, ok := node.Range.(ast.RangeExpr)
	if !ok {
		rangeValue, err := i.evalExpr(env, pkgName, node.Range)
		if err != nil {
			return RangeValue{}, err
		}
		if rangeValue.hasError {
			return RangeValue{}, fmt.Errorf("runtime invariant violation: unhandled error reached for loop range")
		}
		if rangeValue.value.Kind != ValueRange {
			return RangeValue{}, fmt.Errorf("runtime invariant violation: for loop expected Range, got %s", rangeValue.value.Kind)
		}
		if !rangeValue.value.Range.HasStart || !rangeValue.value.Range.HasEnd {
			return RangeValue{}, fmt.Errorf("runtime error: for loop range requires start and end")
		}
		return rangeValue.value.Range, nil
	}

	if node.Direction != ast.ForDirectionDesc {
		rangeValue, err := i.evalRangeExpr(env, pkgName, ast.RangeExpr{Start: rangeExpr.Start, End: rangeExpr.End, Step: rangeExpr.Step})
		if err != nil {
			return RangeValue{}, err
		}
		if rangeValue.Kind != ValueRange {
			return RangeValue{}, fmt.Errorf("runtime invariant violation: for loop expected Range, got %s", rangeValue.Kind)
		}
		return rangeValue.Range, nil
	}
	if rangeExpr.Start == nil || rangeExpr.End == nil {
		return RangeValue{}, fmt.Errorf("runtime error: for loop range requires start and end")
	}
	if rangeExpr.Step != nil {
		return RangeValue{}, fmt.Errorf("runtime error: for loop cannot use both step and descend")
	}
	startValue, err := i.evalExpr(env, pkgName, rangeExpr.Start)
	if err != nil {
		return RangeValue{}, err
	}
	if startValue.hasError {
		return RangeValue{}, fmt.Errorf("runtime invariant violation: unhandled error reached range start")
	}
	if startValue.value.Kind != ValueInt || !startValue.value.Dimension.IsDimensionless() {
		return RangeValue{}, fmt.Errorf("runtime error: range start must be Int, got %s", valueTypeName(startValue.value))
	}
	endValue, err := i.evalExpr(env, pkgName, rangeExpr.End)
	if err != nil {
		return RangeValue{}, err
	}
	if endValue.hasError {
		return RangeValue{}, fmt.Errorf("runtime invariant violation: unhandled error reached range end")
	}
	if endValue.value.Kind != ValueInt || !endValue.value.Dimension.IsDimensionless() {
		return RangeValue{}, fmt.Errorf("runtime error: range end must be Int, got %s", valueTypeName(endValue.value))
	}
	resolved := RangeValue{Start: startValue.value.Int, HasStart: true, End: endValue.value.Int, HasEnd: true, Step: 1}
	step := int64(1)
	if node.DescendStep != nil {
		stepValue, err := i.evalExpr(env, pkgName, node.DescendStep)
		if err != nil {
			return RangeValue{}, err
		}
		if stepValue.hasError {
			return RangeValue{}, fmt.Errorf("runtime invariant violation: unhandled error reached descend step")
		}
		if stepValue.value.Kind != ValueInt || !stepValue.value.Dimension.IsDimensionless() {
			return RangeValue{}, fmt.Errorf("runtime error: descending for loop descend step must be Int, got %s", valueTypeName(stepValue.value))
		}
		step = stepValue.value.Int
	}
	if step <= 0 {
		return RangeValue{}, fmt.Errorf("runtime error: descending for loop requires positive descend step, got %d", step)
	}
	if resolved.Start < resolved.End {
		return RangeValue{}, fmt.Errorf("runtime error: descending range start must be greater than or equal to end, got %d..%d", resolved.Start, resolved.End)
	}
	resolved.Step = step
	resolved.HasStep = node.DescendStep != nil
	return resolved, nil
}

func (i interpreter) evalRangeExpr(env *environment, pkgName string, expr ast.RangeExpr) (Value, error) {
	rangeValue := RangeValue{Step: 1}
	if expr.Start != nil {
		start, err := i.evalExpr(env, pkgName, expr.Start)
		if err != nil {
			return Value{}, err
		}
		if start.hasError {
			return Value{}, fmt.Errorf("runtime invariant violation: unhandled error reached range start")
		}
		if start.value.Kind != ValueInt || !start.value.Dimension.IsDimensionless() {
			return Value{}, fmt.Errorf("runtime error: range start must be Int, got %s", valueTypeName(start.value))
		}
		rangeValue.Start = start.value.Int
		rangeValue.HasStart = true
	}
	if expr.End != nil {
		end, err := i.evalExpr(env, pkgName, expr.End)
		if err != nil {
			return Value{}, err
		}
		if end.hasError {
			return Value{}, fmt.Errorf("runtime invariant violation: unhandled error reached range end")
		}
		if end.value.Kind != ValueInt || !end.value.Dimension.IsDimensionless() {
			return Value{}, fmt.Errorf("runtime error: range end must be Int, got %s", valueTypeName(end.value))
		}
		rangeValue.End = end.value.Int
		rangeValue.HasEnd = true
	}
	if expr.Step != nil {
		if expr.Start == nil || expr.End == nil {
			return Value{}, fmt.Errorf("runtime error: open-ended stepped ranges are not supported in M0")
		}
		stepValue, err := i.evalExpr(env, pkgName, expr.Step)
		if err != nil {
			return Value{}, err
		}
		if stepValue.hasError {
			return Value{}, fmt.Errorf("runtime invariant violation: unhandled error reached range step")
		}
		if stepValue.value.Kind != ValueInt || !stepValue.value.Dimension.IsDimensionless() {
			return Value{}, fmt.Errorf("runtime error: range step must be Int, got %s", valueTypeName(stepValue.value))
		}
		rangeValue.Step = stepValue.value.Int
		rangeValue.HasStep = true
	}
	if rangeValue.Step <= 0 {
		return Value{}, fmt.Errorf("runtime error: range step must be positive, got %d", rangeValue.Step)
	}
	if rangeValue.HasStart && rangeValue.HasEnd && rangeValue.Start > rangeValue.End {
		return Value{}, fmt.Errorf("runtime error: range start must be less than or equal to end, got %d..%d", rangeValue.Start, rangeValue.End)
	}
	return Value{Kind: ValueRange, Range: rangeValue}, nil
}

// filledRowExtent is the length of the row that `rows[i] = [value ...]`
// replaces, which is the length the new row is filled to.
func filledRowExtent(rows Value, indices []int64) (int64, error) {
	if rows.Kind != ValueArray || len(indices) != 1 {
		return 0, fmt.Errorf("runtime invariant violation: `value ...` reached an assignment that fixes no length")
	}
	if indices[0] < 0 || indices[0] >= int64(len(rows.Array)) {
		return 0, fmt.Errorf("runtime error: index %d out of bounds for array of length %d", indices[0], len(rows.Array))
	}
	row := rows.Array[indices[0]]
	if row.Kind != ValueArray {
		return 0, fmt.Errorf("runtime invariant violation: `value ...` reached an assignment to an element that is not a row")
	}
	return int64(len(row.Array)), nil
}

func (i interpreter) evalArrayLiteralExpr(env *environment, pkgName string, expr ast.ArrayLiteralExpr) (evalResult, error) {
	return i.evalArrayLiteralWithExtent(env, pkgName, expr, noExtent)
}

// noExtent says that nothing fixes the length of the array being built, so
// its literal cannot end in `value ...`.
const noExtent = int64(-1)

// evalArrayLiteralWithExtent evaluates an array literal that may end in
// `value ...`. extent is the length the surrounding construct fixes: the row
// count of a record table, or the length of the row being replaced.
func (i interpreter) evalArrayLiteralWithExtent(env *environment, pkgName string, expr ast.ArrayLiteralExpr, extent int64) (evalResult, error) {
	elements, propagated, err := i.evalLiteralElements(env, pkgName, expr.Elements, extent, "array")
	if err != nil || propagated.hasError {
		return propagated, err
	}
	elements, err = sameKindElements(elements)
	if err != nil {
		return evalResult{}, err
	}
	return evalResult{value: Value{Kind: ValueArray, Array: elements}}, nil
}

// evalRepeatCount evaluates the count of `value ... count` or of a repeated
// matrix row. A negative count is a runtime error; zero is a count. The
// second result carries an error that `?` propagated out of the count.
func (i interpreter) evalRepeatCount(env *environment, pkgName string, count ast.Expr) (int64, evalResult, error) {
	result, err := i.evalExpr(env, pkgName, count)
	if err != nil {
		return 0, evalResult{}, err
	}
	if result.hasError {
		return 0, evalResult{hasError: true, errorVal: result.errorVal}, nil
	}
	if result.value.Kind != ValueInt {
		return 0, evalResult{}, fmt.Errorf("runtime invariant violation: repeat count must be Int")
	}
	if result.value.Int < 0 {
		return 0, evalResult{}, fmt.Errorf("runtime error: repeat count must not be negative, got %d", result.value.Int)
	}
	return result.value.Int, evalResult{}, nil
}

// evalLiteralElements evaluates the elements of an array, vector or
// matrix-row literal, in order. A repeated element is evaluated once for
// each element it stands for, exactly as if it had been written out that
// many times; its count is evaluated once, before any of them.
//
// The second result carries an error that `?` propagated out of an element
// or a count; the literal then has no value and the error is the result of
// the expression it belongs to.
func (i interpreter) evalLiteralElements(env *environment, pkgName string, elementExprs []ast.Expr, extent int64, kind string) ([]Value, evalResult, error) {
	elements := make([]Value, 0, len(elementExprs))
	var propagated evalResult
	evaluate := func(valueExpr ast.Expr) error {
		element, err := i.evalExpr(env, pkgName, valueExpr)
		if err != nil {
			return err
		}
		if element.hasError {
			propagated = evalResult{hasError: true, errorVal: element.errorVal}
			return nil
		}
		elements = append(elements, element.value)
		return nil
	}
	for _, elementExpr := range elementExprs {
		repeat, repeated := elementExpr.(ast.RepeatExpr)
		if !repeated {
			if err := evaluate(elementExpr); err != nil || propagated.hasError {
				return nil, propagated, err
			}
			continue
		}
		var count int64
		if repeat.IsFill() {
			if extent == noExtent {
				return nil, evalResult{}, fmt.Errorf("runtime invariant violation: `value ...` reached an %s literal with no fixed length", kind)
			}
			count = extent - int64(len(elements))
			if count < 0 {
				return nil, evalResult{}, fmt.Errorf("runtime error: array literal has %d elements before `...` and its length is fixed at %d", len(elements), extent)
			}
		} else {
			var err error
			if count, propagated, err = i.evalRepeatCount(env, pkgName, repeat.Count); err != nil || propagated.hasError {
				return nil, propagated, err
			}
		}
		for n := int64(0); n < count; n++ {
			if err := evaluate(repeat.Value); err != nil || propagated.hasError {
				return nil, propagated, err
			}
		}
	}
	return elements, evalResult{}, nil
}

func (i interpreter) evalVectorLiteralExpr(env *environment, pkgName string, expr ast.VectorLiteralExpr) (evalResult, error) {
	if len(expr.Elements) == 0 {
		return evalResult{}, errors.New("runtime invariant violation: empty vector literals are not supported")
	}
	elements, propagated, err := i.evalLiteralElements(env, pkgName, expr.Elements, noExtent, "vector")
	if err != nil || propagated.hasError {
		return propagated, err
	}
	var firstType string
	for idx, element := range elements {
		if !isNumericValue(element) {
			return evalResult{}, fmt.Errorf("runtime invariant violation: vector elements must be numeric, got %s", valueTypeName(element))
		}
		if idx == 0 {
			firstType = valueTypeName(element)
		} else if valueTypeName(element) != firstType {
			return evalResult{}, errors.New("runtime invariant violation: Vector literals require homogeneous element type")
		}
	}
	return evalResult{value: Value{Kind: ValueVector, Vector: elements}}, nil
}

func (i interpreter) evalMatrixLiteralExpr(env *environment, pkgName string, expr ast.MatrixLiteralExpr) (evalResult, error) {
	if len(expr.Rows) == 0 {
		return evalResult{}, errors.New("runtime invariant violation: empty matrix literals are not supported")
	}
	rows, cols := 0, -1
	var elements []Value
	var firstType string
	for r, row := range expr.Rows {
		// A row written `[...] ... count` is evaluated count times, each time
		// as a row of its own.
		times := int64(1)
		if count := expr.RowCount(r); count != nil {
			var err error
			var propagated evalResult
			if times, propagated, err = i.evalRepeatCount(env, pkgName, count); err != nil || propagated.hasError {
				return propagated, err
			}
		}
		for n := int64(0); n < times; n++ {
			rowValues, propagated, err := i.evalLiteralElements(env, pkgName, row, noExtent, "matrix")
			if err != nil || propagated.hasError {
				return propagated, err
			}
			if cols < 0 {
				cols = len(rowValues)
			} else if len(rowValues) != cols {
				return evalResult{}, fmt.Errorf("runtime error: matrix rows must all have equal length: expected %d, got %d", cols, len(rowValues))
			}
			for _, element := range rowValues {
				if !isNumericValue(element) {
					return evalResult{}, fmt.Errorf("runtime invariant violation: matrix elements must be numeric, got %s", valueTypeName(element))
				}
				if firstType == "" {
					firstType = valueTypeName(element)
				} else if valueTypeName(element) != firstType {
					return evalResult{}, errors.New("runtime invariant violation: Matrix literals require homogeneous element type")
				}
			}
			elements = append(elements, rowValues...)
			rows++
		}
	}
	if cols < 0 {
		// No row was evaluated: every row was repeated zero times.
		cols = 0
	}
	return evalResult{value: Value{Kind: ValueMatrix, Matrix: MatrixValue{Rows: rows, Cols: cols, Elements: elements}}}, nil
}

func (i interpreter) evalRecordLiteralExpr(env *environment, pkgName string, expr ast.RecordLiteralExpr) (evalResult, error) {
	recordDecl, resolvedTypeName, ok := i.lookupRecordDecl(pkgName, expr.TypeName)
	if !ok {
		return evalResult{}, fmt.Errorf("runtime invariant violation: unknown record type %s", expr.TypeName)
	}

	fieldValues := make(map[string]Value, len(recordDecl.Fields))
	seen := make(map[string]struct{}, len(expr.Fields))
	// A column of a record table that ends in `value ...` is completed to the
	// table's row count. The columns that state their length are evaluated
	// first, in the order written, and the first of them gives the count; the
	// filled columns follow, in the order written.
	var filledColumns []ast.RecordLiteralField
	tableExtent := noExtent
	for _, field := range expr.Fields {
		if _, exists := seen[field.Name]; exists {
			return evalResult{}, fmt.Errorf("runtime invariant violation: record '%s' field '%s' specified more than once", expr.TypeName, field.Name)
		}
		seen[field.Name] = struct{}{}

		foundDecl := false
		for _, declField := range recordDecl.Fields {
			if declField.Name == field.Name {
				foundDecl = true
				break
			}
		}
		if !foundDecl {
			return evalResult{}, fmt.Errorf("runtime invariant violation: record '%s' has no field '%s'", expr.TypeName, field.Name)
		}
		if _, fill := ast.EndsInFill(field.Value); fill && recordDecl.IsTable {
			filledColumns = append(filledColumns, field)
			continue
		}
		value, err := i.evalExpr(env, pkgName, field.Value)
		if err != nil {
			return evalResult{}, err
		}
		if value.hasError {
			return evalResult{hasError: true, errorVal: value.errorVal}, nil
		}
		fieldValues[field.Name] = value.value
		if tableExtent == noExtent && recordDecl.IsTable && value.value.Kind == ValueArray {
			tableExtent = int64(len(value.value.Array))
		}
	}
	for _, field := range filledColumns {
		literal, _ := ast.EndsInFill(field.Value)
		if tableExtent == noExtent {
			return evalResult{}, fmt.Errorf("runtime invariant violation: record table '%s' has no column that gives its row count", expr.TypeName)
		}
		column, err := i.evalArrayLiteralWithExtent(env, pkgName, literal, tableExtent)
		if err != nil {
			return evalResult{}, err
		}
		if column.hasError {
			return evalResult{hasError: true, errorVal: column.errorVal}, nil
		}
		fieldValues[field.Name] = column.value
	}

	fieldOrder := make([]string, 0, len(recordDecl.Fields))
	declaringPackage := packageForTypeName(pkgName, resolvedTypeName)
	for _, field := range recordDecl.Fields {
		if _, exists := seen[field.Name]; !exists {
			return evalResult{}, fmt.Errorf("runtime invariant violation: record '%s' missing field '%s'", expr.TypeName, field.Name)
		}
		fieldOrder = append(fieldOrder, field.Name)
		fieldValues[field.Name] = i.conform(fieldValues[field.Name], storedFieldType(recordDecl, field), declaringPackage)
	}
	if recordDecl.IsTable && len(recordDecl.Fields) > 0 {
		lengths := make([]string, 0, len(recordDecl.Fields))
		want := -1
		mismatch := false
		for _, field := range recordDecl.Fields {
			column := fieldValues[field.Name]
			if column.Kind != ValueArray {
				return evalResult{}, fmt.Errorf("runtime invariant violation: record table '%s' column '%s' is not an array", expr.TypeName, field.Name)
			}
			length := len(column.Array)
			lengths = append(lengths, fmt.Sprintf("%s: %d", field.Name, length))
			if want < 0 {
				want = length
			} else if length != want {
				mismatch = true
			}
		}
		if mismatch {
			return evalResult{}, fmt.Errorf("runtime error [OCT-RTBL003]: record table '%s' columns have inconsistent lengths: %s", expr.TypeName, strings.Join(lengths, ", "))
		}
	}
	record := RecordValue{TypeName: resolvedTypeName, FieldOrder: fieldOrder, Fields: fieldValues}
	if recordDecl.IsTable && i.staticProofs != nil {
		record.StaticSubject = i.staticProofs.newSubject(resolvedTypeName)
	}
	return evalResult{value: Value{Kind: ValueRecord, Record: record}}, nil
}

func (i interpreter) evalRecordUpdateExpr(env *environment, pkgName string, expr ast.RecordUpdateExpr) (evalResult, error) {
	source, err := i.evalExpr(env, pkgName, expr.Source)
	if err != nil {
		return evalResult{}, err
	}
	if source.hasError {
		return evalResult{hasError: true, errorVal: source.errorVal}, nil
	}
	if source.value.Kind != ValueRecord {
		return evalResult{}, fmt.Errorf("runtime invariant violation: record update requires record value, got %s", valueTypeName(source.value))
	}
	recordDecl, _, isRecord := i.lookupRecordDecl(pkgName, source.value.Record.TypeName)
	isTable := isRecord && recordDecl.IsTable
	wantExtent := -1
	if isTable && len(recordDecl.Fields) > 0 {
		first := source.value.Record.Fields[recordDecl.Fields[0].Name]
		wantExtent = len(first.Array)
	}

	fields := make(map[string]Value, len(source.value.Record.Fields))
	for name, value := range source.value.Record.Fields {
		fields[name] = value
	}
	for _, field := range expr.Fields {
		var value evalResult
		var err error
		if literal, fill := ast.EndsInFill(field.Value); fill && isTable {
			// The table being updated fixes the length of a replacement
			// column, so the column may end in `value ...`.
			value, err = i.evalArrayLiteralWithExtent(env, pkgName, literal, int64(wantExtent))
		} else {
			value, err = i.evalExpr(env, pkgName, field.Value)
		}
		if err != nil {
			return evalResult{}, err
		}
		if value.hasError {
			return evalResult{hasError: true, errorVal: value.errorVal}, nil
		}
		if isTable {
			if value.value.Kind != ValueArray {
				return evalResult{}, fmt.Errorf("runtime invariant violation: record table '%s' replacement column '%s' is not an array", source.value.Record.TypeName, field.Name)
			}
			if len(value.value.Array) != wantExtent {
				return evalResult{}, fmt.Errorf("runtime error [OCT-RTBL004]: record table '%s' replacement column '%s' has extent %d; expected %d", source.value.Record.TypeName, field.Name, len(value.value.Array), wantExtent)
			}
		}
		fields[field.Name] = i.conformField(value.value, fields[field.Name], recordDecl, isRecord, field.Name, packageForTypeName(pkgName, source.value.Record.TypeName))
	}

	record := RecordValue{TypeName: source.value.Record.TypeName, FieldOrder: append([]string(nil), source.value.Record.FieldOrder...), Fields: fields}
	if isTable && i.staticProofs != nil {
		// Every immutable table transformation creates a fresh subject. Facts for
		// the old value cannot attach accidentally; the new value is re-proved.
		record.StaticSubject = i.staticProofs.newSubject(source.value.Record.TypeName)
	}
	return evalResult{value: Value{Kind: ValueRecord, Record: record}}, nil
}

func (i interpreter) lookupRecordDecl(currentPackage string, typeName string) (ast.RecordDecl, string, bool) {
	if pkgName, localName, ok := splitQualifiedTypeName(typeName); ok {
		recordDecl, exists := i.records[pkgName+"."+localName]
		return recordDecl, pkgName + "." + localName, exists
	}
	recordDecl, exists := i.records[currentPackage+"."+typeName]
	return recordDecl, typeName, exists
}

func (i interpreter) lookupEnumDecl(currentPackage string, typeName string) (ast.EnumDecl, string, bool) {
	if pkgName, localName, ok := splitQualifiedTypeName(typeName); ok {
		enumDecl, exists := i.enums[pkgName+"."+localName]
		return enumDecl, pkgName + "." + localName, exists
	}
	enumDecl, exists := i.enums[currentPackage+"."+typeName]
	return enumDecl, typeName, exists
}

func lookupEnumVariant(enumDecl ast.EnumDecl, variantName string) (ast.EnumVariantDecl, bool) {
	for _, variant := range enumDecl.Variants {
		if variant.Name == variantName {
			return variant, true
		}
	}
	return ast.EnumVariantDecl{}, false
}

func enumVariantFromCallee(expr ast.Expr) (string, string, bool) {
	fieldAccess, ok := expr.(ast.FieldAccessExpr)
	if !ok {
		return "", "", false
	}
	if identifier, ok := fieldAccess.Target.(ast.IdentifierExpr); ok {
		return identifier.Name, fieldAccess.Field, true
	}
	enumName, ok := flattenQualifiedEnumTarget(fieldAccess.Target)
	if ok {
		return enumName, fieldAccess.Field, true
	}
	return "", "", false
}

func splitQualifiedTypeName(typeName string) (string, string, bool) {
	dot := strings.Index(typeName, ".")
	if dot <= 0 || dot == len(typeName)-1 {
		return "", "", false
	}
	if strings.Contains(typeName[dot+1:], ".") {
		return "", "", false
	}
	return typeName[:dot], typeName[dot+1:], true
}

func flattenQualifiedEnumTarget(expr ast.Expr) (string, bool) {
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

func evalBinaryExpr(operator string, left Value, right Value) (Value, error) {
	if operator == "and" || operator == "or" {
		if left.Kind != ValueBool || right.Kind != ValueBool {
			return Value{}, fmt.Errorf("runtime invariant violation: operator %q requires Bool operands", operator)
		}
		if operator == "and" {
			return Value{Kind: ValueBool, Bool: left.Bool && right.Bool}, nil
		}
		return Value{Kind: ValueBool, Bool: left.Bool || right.Bool}, nil
	}
	if isComparisonOperator(operator) {
		return evalComparisonExpr(operator, left, right)
	}
	if isRepresentationalFieldValue(left) || isRepresentationalFieldValue(right) {
		return evalRepresentationalFieldBinaryExpr(operator, left, right)
	}
	if left.Kind == ValueVector || right.Kind == ValueVector || left.Kind == ValueMatrix || right.Kind == ValueMatrix {
		return evalLinearBinaryExpr(operator, left, right)
	}
	if operator == "+" && left.Kind == ValueString && right.Kind == ValueString {
		return Value{Kind: ValueString, Text: left.Text + right.Text}, nil
	}
	if left.Kind == ValueRange || right.Kind == ValueRange || left.Kind == ValueString || right.Kind == ValueString || left.Kind == ValueBytes || right.Kind == ValueBytes || left.Kind == ValueError || right.Kind == ValueError || left.Kind == ValueEnum || right.Kind == ValueEnum || left.Kind == ValueRecord || right.Kind == ValueRecord {
		return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
	}
	if left.Kind == ValueArray || right.Kind == ValueArray {
		return evalArrayBinaryExpr(operator, left, right)
	}
	if left.Kind == ValueBool || right.Kind == ValueBool {
		return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
	}
	if left.Kind == ValueComplex || right.Kind == ValueComplex {
		return evalComplexBinaryExpr(operator, left, right)
	}

	if (operator == "/" || operator == "%") && isZero(right) {
		if operator == "/" {
			return Value{}, errors.New("runtime error: division by zero")
		}
		return Value{}, errors.New("runtime error: modulo by zero")
	}
	if (operator == "+" || operator == "-") && left.Dimension != right.Dimension {
		return Value{}, fmt.Errorf("runtime invariant violation: cannot %s %s and %s", operatorName(operator), formatDimension(left.Dimension), formatDimension(right.Dimension))
	}

	if left.Kind == ValueInt && right.Kind == ValueInt {
		resultDim := combineDimensions(operator, left.Dimension, right.Dimension)
		if operator != "/" || resultDim.IsDimensionless() {
			return evalIntBinaryExpr(operator, left, right)
		}
	}

	leftFloat, err := asFloat(left)
	if err != nil {
		return Value{}, err
	}
	rightFloat, err := asFloat(right)
	if err != nil {
		return Value{}, err
	}

	resultDim := combineDimensions(operator, left.Dimension, right.Dimension)
	switch operator {
	case "+":
		return Value{Kind: ValueFloat, Float: leftFloat + rightFloat, Dimension: resultDim}, nil
	case "-":
		return Value{Kind: ValueFloat, Float: leftFloat - rightFloat, Dimension: resultDim}, nil
	case "*":
		return Value{Kind: ValueFloat, Float: leftFloat * rightFloat, Dimension: resultDim}, nil
	case "/":
		return Value{Kind: ValueFloat, Float: leftFloat / rightFloat, Dimension: resultDim}, nil
	default:
		return Value{}, fmt.Errorf("runtime invariant violation: unsupported operator %q", operator)
	}
}

func isRepresentationalFieldValue(value Value) bool {
	return value.Kind == ValueDiffOp || value.Kind == ValueFieldOp
}

func evalRepresentationalFieldBinaryExpr(operator string, left Value, right Value) (Value, error) {
	if !isLinearElementwiseOperator(operator) {
		return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
	}
	if right.Kind == ValueArray || right.Kind == ValueRecord || right.Kind == ValueEnum || right.Kind == ValueError || right.Kind == ValueRange || right.Kind == ValueString || right.Kind == ValueBool {
		return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
	}
	if left.Kind == ValueArray || left.Kind == ValueRecord || left.Kind == ValueEnum || left.Kind == ValueError || left.Kind == ValueRange || left.Kind == ValueString || left.Kind == ValueBool {
		return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
	}
	leftCopy := cloneValue(left)
	rightCopy := cloneValue(right)
	return Value{Kind: ValueFieldOp, FieldOp: FieldOpValue{Operator: operator, Left: &leftCopy, Right: &rightCopy}}, nil
}

func buildFieldProjection(target Value, indices []int64) (Value, error) {
	labels := make([]string, 0, len(indices))
	for _, index := range indices {
		labels = append(labels, strconv.FormatInt(index, 10))
	}
	indexVector := Value{Kind: ValueVector, Vector: make([]Value, len(labels))}
	for i := range labels {
		indexVector.Vector[i] = Value{Kind: ValueString, Text: labels[i]}
	}
	indexVectorCopy := cloneValue(indexVector)
	targetCopy := cloneValue(target)
	return Value{Kind: ValueDiffOp, DiffOp: DifferentialOpValue{
		Operator: "Project",
		Operand: &Value{
			Kind: ValueFieldOp,
			FieldOp: FieldOpValue{
				Operator: ",",
				Left:     &targetCopy,
				Right:    &indexVectorCopy,
			},
		},
	}}, nil
}

func evalLinearBinaryExpr(operator string, left Value, right Value) (Value, error) {
	if operator == "@" {
		if left.Kind == ValueMatrix && right.Kind == ValueMatrix {
			return evalMatrixMultiply(left, right)
		}
		if left.Kind == ValueMatrix && right.Kind == ValueVector {
			return evalMatrixVectorMultiply(left, right)
		}
		if left.Kind == ValueVector && right.Kind == ValueMatrix {
			return evalVectorMatrixMultiply(left, right)
		}
		if left.Kind == ValueVector && right.Kind == ValueVector {
			return evalVectorDot(left, right)
		}
		return Value{}, fmt.Errorf("runtime invariant violation: operator '@' not defined for %s and %s", valueTypeName(left), valueTypeName(right))
	}
	if !isLinearElementwiseOperator(operator) {
		return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
	}
	if (left.Kind == ValueVector || left.Kind == ValueMatrix) && isNumericValue(right) {
		return evalLinearScalarExpansion(operator, left, right)
	}
	if (right.Kind == ValueVector || right.Kind == ValueMatrix) && isNumericValue(left) {
		return evalLinearScalarExpansion(operator, right, left)
	}
	if left.Kind == ValueVector && right.Kind == ValueVector {
		if len(left.Vector) != len(right.Vector) {
			return Value{}, fmt.Errorf("runtime error: vector lengths must match; got %d and %d", len(left.Vector), len(right.Vector))
		}
		result := make([]Value, len(left.Vector))
		for i := range left.Vector {
			v, err := evalBinaryExpr(operator, left.Vector[i], right.Vector[i])
			if err != nil {
				return Value{}, err
			}
			result[i] = v
		}
		return Value{Kind: ValueVector, Vector: result}, nil
	}
	if left.Kind == ValueMatrix && right.Kind == ValueMatrix {
		if left.Matrix.Rows != right.Matrix.Rows || left.Matrix.Cols != right.Matrix.Cols {
			return Value{}, fmt.Errorf("runtime error: matrix shapes must match; got %dx%d and %dx%d", left.Matrix.Rows, left.Matrix.Cols, right.Matrix.Rows, right.Matrix.Cols)
		}
		result := make([]Value, len(left.Matrix.Elements))
		for i := range left.Matrix.Elements {
			v, err := evalBinaryExpr(operator, left.Matrix.Elements[i], right.Matrix.Elements[i])
			if err != nil {
				return Value{}, err
			}
			result[i] = v
		}
		return Value{Kind: ValueMatrix, Matrix: MatrixValue{Rows: left.Matrix.Rows, Cols: left.Matrix.Cols, Elements: result}}, nil
	}
	return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
}

func isLinearElementwiseOperator(operator string) bool {
	return operator == "+" || operator == "-" || operator == "*" || operator == "/"
}

func evalLinearScalarExpansion(operator string, container Value, scalar Value) (Value, error) {
	if container.Kind == ValueVector {
		result := make([]Value, len(container.Vector))
		for i := range container.Vector {
			v, err := evalBinaryExpr(operator, container.Vector[i], scalar)
			if err != nil {
				return Value{}, err
			}
			result[i] = v
		}
		return Value{Kind: ValueVector, Vector: result}, nil
	}
	result := make([]Value, len(container.Matrix.Elements))
	for i := range container.Matrix.Elements {
		v, err := evalBinaryExpr(operator, container.Matrix.Elements[i], scalar)
		if err != nil {
			return Value{}, err
		}
		result[i] = v
	}
	return Value{Kind: ValueMatrix, Matrix: MatrixValue{Rows: container.Matrix.Rows, Cols: container.Matrix.Cols, Elements: result}}, nil
}

func evalMatrixVectorMultiply(left Value, right Value) (Value, error) {
	if left.Matrix.Cols != len(right.Vector) {
		return Value{}, fmt.Errorf("runtime error: matrix multiplication requires left cols = right rows; got %dx%d and %d", left.Matrix.Rows, left.Matrix.Cols, len(right.Vector))
	}
	result := make([]Value, left.Matrix.Rows)
	for r := 0; r < left.Matrix.Rows; r++ {
		acc := Value{}
		for c := 0; c < left.Matrix.Cols; c++ {
			term, err := evalBinaryExpr("*", left.Matrix.Elements[r*left.Matrix.Cols+c], right.Vector[c])
			if err != nil {
				return Value{}, err
			}
			if c == 0 {
				acc = term
			} else {
				acc, err = evalBinaryExpr("+", acc, term)
				if err != nil {
					return Value{}, err
				}
			}
		}
		result[r] = acc
	}
	return Value{Kind: ValueVector, Vector: result}, nil
}

func evalVectorMatrixMultiply(left Value, right Value) (Value, error) {
	if len(left.Vector) != right.Matrix.Rows {
		return Value{}, fmt.Errorf("runtime error: matrix multiplication requires left cols = right rows; got %d and %dx%d", len(left.Vector), right.Matrix.Rows, right.Matrix.Cols)
	}
	result := make([]Value, right.Matrix.Cols)
	for c := 0; c < right.Matrix.Cols; c++ {
		acc := Value{}
		for r := 0; r < right.Matrix.Rows; r++ {
			term, err := evalBinaryExpr("*", left.Vector[r], right.Matrix.Elements[r*right.Matrix.Cols+c])
			if err != nil {
				return Value{}, err
			}
			if r == 0 {
				acc = term
			} else {
				acc, err = evalBinaryExpr("+", acc, term)
				if err != nil {
					return Value{}, err
				}
			}
		}
		result[c] = acc
	}
	return Value{Kind: ValueVector, Vector: result}, nil
}

func evalVectorDot(left Value, right Value) (Value, error) {
	if len(left.Vector) != len(right.Vector) {
		return Value{}, fmt.Errorf("runtime error: vector dot product requires matching lengths; got %d and %d", len(left.Vector), len(right.Vector))
	}
	if len(left.Vector) == 0 {
		return Value{}, fmt.Errorf("runtime error: vector dot product requires non-empty vectors")
	}
	acc := Value{}
	for idx := range left.Vector {
		term, err := evalBinaryExpr("*", left.Vector[idx], right.Vector[idx])
		if err != nil {
			return Value{}, err
		}
		if idx == 0 {
			acc = term
		} else {
			acc, err = evalBinaryExpr("+", acc, term)
			if err != nil {
				return Value{}, err
			}
		}
	}
	return acc, nil
}

func evalMatrixMultiply(left Value, right Value) (Value, error) {
	if left.Matrix.Cols != right.Matrix.Rows {
		return Value{}, fmt.Errorf("runtime error: matrix multiplication requires left cols = right rows; got %dx%d and %dx%d", left.Matrix.Rows, left.Matrix.Cols, right.Matrix.Rows, right.Matrix.Cols)
	}
	rows, cols, inner := left.Matrix.Rows, right.Matrix.Cols, left.Matrix.Cols
	result := make([]Value, rows*cols)
	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			acc := Value{}
			for k := 0; k < inner; k++ {
				term, err := evalBinaryExpr("*", left.Matrix.Elements[r*inner+k], right.Matrix.Elements[k*cols+c])
				if err != nil {
					return Value{}, err
				}
				if k == 0 {
					acc = term
				} else {
					acc, err = evalBinaryExpr("+", acc, term)
					if err != nil {
						return Value{}, err
					}
				}
			}
			result[r*cols+c] = acc
		}
	}
	return Value{Kind: ValueMatrix, Matrix: MatrixValue{Rows: rows, Cols: cols, Elements: result}}, nil
}

func evalArrayBinaryExpr(operator string, left Value, right Value) (Value, error) {
	if left.Kind == ValueArray && right.Kind == ValueArray {
		if isComparisonOperator(operator) {
			return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
		}
		if len(left.Array) != len(right.Array) {
			return Value{}, fmt.Errorf("runtime error: array length mismatch: %d vs %d", len(left.Array), len(right.Array))
		}
		result := make([]Value, 0, len(left.Array))
		for i := range left.Array {
			element, err := evalBinaryExpr(operator, left.Array[i], right.Array[i])
			if err != nil {
				return Value{}, err
			}
			result = append(result, element)
		}
		return Value{Kind: ValueArray, Array: result}, nil
	}
	if left.Kind == ValueArray {
		result := make([]Value, 0, len(left.Array))
		for i := range left.Array {
			element, err := evalBinaryExpr(operator, left.Array[i], right)
			if err != nil {
				return Value{}, err
			}
			result = append(result, element)
		}
		return Value{Kind: ValueArray, Array: result}, nil
	}
	if right.Kind == ValueArray {
		result := make([]Value, 0, len(right.Array))
		for i := range right.Array {
			element, err := evalBinaryExpr(operator, left, right.Array[i])
			if err != nil {
				return Value{}, err
			}
			result = append(result, element)
		}
		return Value{Kind: ValueArray, Array: result}, nil
	}
	return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
}

func evalIntBinaryExpr(operator string, left Value, right Value) (Value, error) {
	resultDim := combineDimensions(operator, left.Dimension, right.Dimension)
	switch operator {
	case "+":
		return Value{Kind: ValueInt, Int: left.Int + right.Int, Dimension: resultDim}, nil
	case "-":
		return Value{Kind: ValueInt, Int: left.Int - right.Int, Dimension: resultDim}, nil
	case "*":
		return Value{Kind: ValueInt, Int: left.Int * right.Int, Dimension: resultDim}, nil
	case "/":
		return Value{Kind: ValueInt, Int: left.Int / right.Int, Dimension: resultDim}, nil
	case "%":
		remainder := left.Int % right.Int
		if remainder < 0 {
			if right.Int > 0 {
				remainder += right.Int
			} else {
				remainder -= right.Int
			}
		}
		return Value{Kind: ValueInt, Int: remainder}, nil
	default:
		return Value{}, fmt.Errorf("runtime invariant violation: unsupported operator %q", operator)
	}
}

func evalComplexBinaryExpr(operator string, left Value, right Value) (Value, error) {
	leftComplex, err := asComplex(left)
	if err != nil {
		return Value{}, err
	}
	rightComplex, err := asComplex(right)
	if err != nil {
		return Value{}, err
	}
	if operator == "/" && rightComplex == 0 {
		return Value{}, errors.New("runtime error: division by zero")
	}
	switch operator {
	case "+":
		return Value{Kind: ValueComplex, Complex: leftComplex + rightComplex}, nil
	case "-":
		return Value{Kind: ValueComplex, Complex: leftComplex - rightComplex}, nil
	case "*":
		return Value{Kind: ValueComplex, Complex: leftComplex * rightComplex}, nil
	case "/":
		return Value{Kind: ValueComplex, Complex: leftComplex / rightComplex}, nil
	default:
		return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
	}
}

func evalComparisonExpr(operator string, left Value, right Value) (Value, error) {
	if left.Kind == ValueArray || right.Kind == ValueArray {
		return evalArrayBinaryExpr(operator, left, right)
	}
	if left.Kind == ValueBytes || right.Kind == ValueBytes || left.Kind == ValueVector || right.Kind == ValueVector || left.Kind == ValueMatrix || right.Kind == ValueMatrix || left.Kind == ValueRecord || right.Kind == ValueRecord || left.Kind == ValueRange || right.Kind == ValueRange || left.Kind == ValueError || right.Kind == ValueError {
		return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
	}
	if (left.Kind == ValueInt || left.Kind == ValueFloat) && (right.Kind == ValueInt || right.Kind == ValueFloat) {
		if left.Dimension != right.Dimension {
			return Value{}, fmt.Errorf("runtime invariant violation: cannot compare %s and %s", valueTypeName(left), valueTypeName(right))
		}
		leftFloat, _ := asFloat(left)
		rightFloat, _ := asFloat(right)
		return Value{Kind: ValueBool, Bool: compareFloat(operator, leftFloat, rightFloat)}, nil
	}
	if isEqualityOperator(operator) {
		if left.Kind == ValueComplex && right.Kind == ValueComplex {
			equal := left.Complex == right.Complex
			if operator == "!=" {
				equal = !equal
			}
			return Value{Kind: ValueBool, Bool: equal}, nil
		}
		if left.Kind == ValueBool && right.Kind == ValueBool {
			equal := left.Bool == right.Bool
			if operator == "!=" {
				equal = !equal
			}
			return Value{Kind: ValueBool, Bool: equal}, nil
		}
		if left.Kind == ValueString && right.Kind == ValueString {
			equal := left.Text == right.Text
			if operator == "!=" {
				equal = !equal
			}
			return Value{Kind: ValueBool, Bool: equal}, nil
		}
		if left.Kind == ValueEnum && right.Kind == ValueEnum {
			if left.Enum.TypeName != right.Enum.TypeName {
				return Value{}, fmt.Errorf("runtime invariant violation: operator %q requires matching enum types", operator)
			}
			equal := left.Enum.Variant == right.Enum.Variant
			if equal {
				switch {
				case left.Enum.Payload == nil && right.Enum.Payload == nil:
					// keep equal
				case left.Enum.Payload == nil || right.Enum.Payload == nil:
					equal = false
				default:
					equal = valuesEqual(*left.Enum.Payload, *right.Enum.Payload)
				}
			}
			if operator == "!=" {
				equal = !equal
			}
			return Value{Kind: ValueBool, Bool: equal}, nil
		}
	}
	return Value{}, fmt.Errorf("runtime invariant violation: operator %q not defined for %s and %s", operator, valueTypeName(left), valueTypeName(right))
}

func compareFloat(operator string, left float64, right float64) bool {
	switch operator {
	case "==":
		return left == right
	case "!=":
		return left != right
	case "<":
		return left < right
	case "<=":
		return left <= right
	case ">":
		return left > right
	case ">=":
		return left >= right
	default:
		return false
	}
}

func asFloat(value Value) (float64, error) {
	switch value.Kind {
	case ValueInt:
		return float64(value.Int), nil
	case ValueFloat:
		return value.Float, nil
	default:
		return 0, fmt.Errorf("runtime invariant violation: expected numeric value, got %s", value.Kind)
	}
}

func asComplex(value Value) (complex128, error) {
	switch value.Kind {
	case ValueInt:
		return complex(float64(value.Int), 0), nil
	case ValueFloat:
		return complex(value.Float, 0), nil
	case ValueComplex:
		return value.Complex, nil
	default:
		return 0, fmt.Errorf("runtime invariant violation: expected Int, Float, or Complex, got %s", value.Kind)
	}
}

func isZero(value Value) bool {
	switch value.Kind {
	case ValueInt:
		return value.Int == 0
	case ValueFloat:
		return value.Float == 0
	default:
		return false
	}
}

func combineDimensions(operator string, left dimension.Dimension, right dimension.Dimension) dimension.Dimension {
	switch operator {
	case "+", "-":
		return left
	case "*":
		return left.Multiply(right)
	case "/":
		return left.Divide(right)
	default:
		return dimension.Zero()
	}
}

func valueTypeName(value Value) string {
	if value.Kind == ValueRecord {
		return value.Record.TypeName
	}
	if value.Kind == ValueEnum {
		return value.Enum.TypeName
	}
	if value.Kind == ValueVector {
		element := "Unknown"
		if len(value.Vector) > 0 {
			element = valueTypeName(value.Vector[0])
		}
		return "Vector<" + element + ">"
	}
	if value.Kind == ValueMatrix {
		element := "Unknown"
		if len(value.Matrix.Elements) > 0 {
			element = valueTypeName(value.Matrix.Elements[0])
		}
		return "Matrix<" + element + ">"
	}
	if value.Kind == ValueFlow {
		if value.Flow == nil {
			return "FlowInstance<invalid>"
		}
		return fmt.Sprintf("FlowInstance<%s>", value.Flow.Decl.ReturnType.Name)
	}
	if value.Kind == ValueFieldOp {
		return "FieldOp"
	}
	if value.Kind == ValueTuple {
		parts := make([]string, 0, len(value.Tuple))
		for _, e := range value.Tuple {
			parts = append(parts, valueTypeName(e))
		}
		return "(" + strings.Join(parts, ", ") + ")"
	}
	base := string(value.Kind)
	if (value.Kind == ValueInt || value.Kind == ValueFloat) && !value.Dimension.IsDimensionless() {
		base += "<" + value.Dimension.String() + ">"
	}
	return base
}

func sameValueType(left Value, right Value) bool {
	if left.Kind != right.Kind {
		return false
	}

	switch left.Kind {
	case ValueInt, ValueFloat:
		return left.Dimension == right.Dimension
	case ValueComplex:
		return true
	case ValueRecord:
		return left.Record.TypeName == right.Record.TypeName
	case ValueEnum:
		return left.Enum.TypeName == right.Enum.TypeName
	default:
		return true
	}
}

func formatUnitSuffix(dim dimension.Dimension) string {
	if dim.IsDimensionless() {
		return ""
	}
	return dim.String()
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

func isComparisonOperator(operator string) bool {
	return isEqualityOperator(operator) || operator == "<" || operator == "<=" || operator == ">" || operator == ">="
}

func isEqualityOperator(operator string) bool {
	return operator == "==" || operator == "!="
}
