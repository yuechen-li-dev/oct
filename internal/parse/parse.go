package parse

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yuechen-li-dev/oct/internal/ast"
	"github.com/yuechen-li-dev/oct/internal/builtin"
	"github.com/yuechen-li-dev/oct/internal/dimension"
	"github.com/yuechen-li-dev/oct/internal/lex"
	"github.com/yuechen-li-dev/oct/internal/source"
	"github.com/yuechen-li-dev/oct/internal/syntax"
)

func BuildFile(result lex.Result) (ast.File, error) {
	parser := parser{
		sourcePath: result.Source.Path,
		sourceText: result.Source.Text,
		tokens:     result.Tokens,
	}

	file, err := parser.parseFile(result.Source)
	if err != nil {
		return ast.File{}, fmt.Errorf("parse %s: %w", result.Source.Path, err)
	}
	file.MarkupSpans = parser.markupSpans
	file.ContextualExpressionStarts = parser.contextualExpressionStarts
	return file, nil
}

type parser struct {
	sourcePath                 string
	sourceText                 string
	tokens                     []lex.Token
	position                   int
	nextUtilityWhenSiteID      int
	docByLine                  map[int]ast.DocComment
	markupSpans                []ast.MarkupSpan
	contextualExpressionStarts []int
	// literalNameBindings records, innermost last, each binding in scope of
	// a name that also begins a literal. See literalNameIsBound.
	literalNameBindings []string
	// matrixRowCountOpen is true while the count of a repeated matrix row is
	// being parsed, outside any bracket of its own. There a `[` starts the
	// next row and does not index the count. See parseMatrixRowCount.
	matrixRowCountOpen bool
	// A following attribute line belongs to the next top-level declaration.
	packageLetOpen bool
}

// `vector[a, b]` is a vector literal, and `vector[i]` indexes a value named
// `vector`. The two have the same shape, so the name decides: where a
// parameter, a `let` or `var`, a loop variable or a match binding named
// `vector` is in scope, `vector[...]` indexes it, and elsewhere it is the
// literal. Scope here is lexical and follows the source order, as it does for
// every other name: a binding is visible from the statement after it to the
// end of its block.
//
// `matrix` needs none of this. Its literal is `matrix[[...]]`, which one token
// of lookahead tells apart from an index.

// enterNameScope returns a mark for leaveNameScope.
func (p *parser) enterNameScope() int { return len(p.literalNameBindings) }

// leaveNameScope drops the bindings made since the mark.
func (p *parser) leaveNameScope(mark int) { p.literalNameBindings = p.literalNameBindings[:mark] }

// bindValueName records that name now refers to a value. Only a name that
// also begins a literal needs recording: `vector`, and `Option`, which begins
// `Option.None` and `Option.Some(value)`. Where a value named `Option` is in
// scope, `Option.Level` reads a field of it.
func (p *parser) bindValueName(name string) {
	if name == "vector" || name == ast.OptionTypeName {
		p.literalNameBindings = append(p.literalNameBindings, name)
	}
}

// literalNameIsBound reports whether name refers to a value at this point.
func (p *parser) literalNameIsBound(name string) bool {
	for _, bound := range p.literalNameBindings {
		if bound == name {
			return true
		}
	}
	return false
}

func (p *parser) parseFile(src source.File) (ast.File, error) {
	p.docByLine = scanDocComments(src.Text)
	file := ast.File{Source: src, IsTest: strings.HasSuffix(src.Path, ".octest"), IsMakeFile: filepath.Base(src.Path) == "Make.oct"}
	if err := p.parseProfileDecl(&file); err != nil {
		return ast.File{}, err
	}
	if p.match(lex.KeywordPackage) {
		packageName, err := p.expect(lex.Identifier, "expected package name")
		if err != nil {
			return ast.File{}, err
		}
		if err := p.rejectBuiltinTypeName(packageName, "package"); err != nil {
			return ast.File{}, err
		}
		file.Package = packageName.Lexeme
	} else if file.Profile == "Verilog" {
		file.Package = "Main"
	} else {
		return ast.File{}, p.errorAtCurrent("missing package declaration")
	}
	if err := p.parseProfileDecl(&file); err != nil {
		return ast.File{}, err
	}

	seenImports := make(map[string]struct{})
	for p.current().Kind == lex.KeywordImport {
		p.advance()
		importName, err := p.expect(lex.Identifier, "expected import package name")
		if err != nil {
			return ast.File{}, err
		}
		if importName.Lexeme == file.Package {
			return ast.File{}, p.errorAtToken(importName, fmt.Sprintf("package '%s' cannot import itself", file.Package))
		}
		if _, exists := seenImports[importName.Lexeme]; exists {
			return ast.File{}, p.errorAtToken(importName, fmt.Sprintf("duplicate import '%s'", importName.Lexeme))
		}
		seenImports[importName.Lexeme] = struct{}{}
		file.Imports = append(file.Imports, importName.Lexeme)
	}

	pendingFact := false
	pendingTheory := false
	pendingArtifact := false
	pendingArtifactCapabilityProvider := ""
	pendingBenchmark := false
	pendingInlineData := make([]ast.InlineDataRow, 0)
	pendingSuites := make([]string, 0)
	var pendingCycleTime ast.Expr
	pendingLane := ""
	pendingLaneReason := ""
	pendingMakePlan := false
	pendingMakePure := false
	pendingMakeNoWhile := false
	pendingRequiresMakeAuthority := false
	for p.current().Kind != lex.EOF {
		if p.current().Kind == lex.Identifier && p.current().Lexeme == "profile" {
			if err := p.parseProfileDecl(&file); err != nil {
				return ast.File{}, err
			}
			continue
		}
		if p.current().Kind == lex.LeftBracket {
			if !file.IsTest && !file.IsMakeFile {
				attrName := "attribute"
				if p.position+1 < len(p.tokens) && p.tokens[p.position+1].Kind == lex.Identifier {
					attrName = "[" + p.tokens[p.position+1].Lexeme + "]"
				}
				return ast.File{}, p.errorAtCurrent(fmt.Sprintf("%s is only valid in .octest files or Make.oct", attrName))
			}
			if file.IsMakeFile {
				attribute, err := p.parseMakeAttribute()
				if err != nil {
					return ast.File{}, err
				}
				switch attribute.kind {
				case "MakePlan":
					if pendingMakePlan {
						return ast.File{}, p.errorAtCurrent("duplicate [MakePlan] attribute on function")
					}
					pendingMakePlan = true
				case "Pure":
					if pendingMakePure {
						return ast.File{}, p.errorAtCurrent("duplicate [Pure] attribute on function")
					}
					if pendingRequiresMakeAuthority {
						return ast.File{}, p.errorAtCurrent("[Pure] and [RequiresAuthority] cannot both apply to the same function")
					}
					pendingMakePure = true
				case "NoWhile":
					if pendingMakeNoWhile {
						return ast.File{}, p.errorAtCurrent("duplicate [NoWhile] attribute on function")
					}
					pendingMakeNoWhile = true
				case "RequiresAuthority":
					if pendingRequiresMakeAuthority {
						return ast.File{}, p.errorAtCurrent("duplicate [RequiresAuthority] attribute on function")
					}
					if pendingMakePure {
						return ast.File{}, p.errorAtCurrent("[Pure] and [RequiresAuthority] cannot both apply to the same function")
					}
					pendingRequiresMakeAuthority = true
				}
				continue
			}
			attribute, err := p.parseTestAttribute()
			if err != nil {
				return ast.File{}, err
			}
			switch attribute.kind {
			case "Fact":
				if pendingFact {
					return ast.File{}, p.errorAtCurrent("duplicate [Fact] attribute on function")
				}
				if pendingTheory {
					return ast.File{}, p.errorAtCurrent("[Fact] and [Theory] cannot both apply to the same function")
				}
				if pendingArtifact {
					return ast.File{}, p.errorAtCurrent("[Artifact] cannot be combined with [Fact]")
				}
				if pendingBenchmark {
					return ast.File{}, p.errorAtCurrent("[Benchmark] cannot be combined with [Fact]")
				}
				pendingFact = true
			case "Theory":
				if pendingTheory {
					return ast.File{}, p.errorAtCurrent("duplicate [Theory] attribute on function")
				}
				if pendingFact {
					return ast.File{}, p.errorAtCurrent("[Fact] and [Theory] cannot both apply to the same function")
				}
				if pendingArtifact {
					return ast.File{}, p.errorAtCurrent("[Artifact] cannot be combined with [Theory]")
				}
				if pendingBenchmark {
					return ast.File{}, p.errorAtCurrent("[Benchmark] cannot be combined with [Theory]")
				}
				pendingTheory = true
			case "Artifact":
				if pendingArtifact {
					return ast.File{}, p.errorAtCurrent("duplicate [Artifact] attribute on function")
				}
				if pendingFact {
					return ast.File{}, p.errorAtCurrent("[Artifact] cannot be combined with [Fact]")
				}
				if pendingTheory {
					return ast.File{}, p.errorAtCurrent("[Artifact] cannot be combined with [Theory]")
				}
				if pendingBenchmark {
					return ast.File{}, p.errorAtCurrent("[Benchmark] cannot be combined with [Artifact]")
				}
				pendingArtifact = true
				pendingArtifactCapabilityProvider = attribute.provider
			case "Benchmark":
				if pendingBenchmark {
					return ast.File{}, p.errorAtCurrent("duplicate [Benchmark] attribute on function")
				}
				if pendingFact {
					return ast.File{}, p.errorAtCurrent("[Benchmark] cannot be combined with [Fact]")
				}
				if pendingTheory {
					return ast.File{}, p.errorAtCurrent("[Benchmark] cannot be combined with [Theory]")
				}
				if pendingArtifact {
					return ast.File{}, p.errorAtCurrent("[Benchmark] cannot be combined with [Artifact]")
				}
				pendingBenchmark = true
			case "InlineData":
				pendingInlineData = append(pendingInlineData, ast.InlineDataRow{Values: attribute.values})
			case "Suite":
				pendingSuites = append(pendingSuites, attribute.suiteName)
			case "CycleTime":
				if pendingCycleTime != nil {
					return ast.File{}, p.errorAtCurrent("duplicate [CycleTime] attribute on function")
				}
				pendingCycleTime = attribute.value
			case "Interpreted", "Compiled":
				lane := strings.ToLower(attribute.kind)
				if pendingLane == lane {
					return ast.File{}, p.errorAtCurrent(fmt.Sprintf("duplicate [%s] attribute on function", attribute.kind))
				}
				if pendingLane != "" {
					return ast.File{}, p.errorAtCurrent("[Interpreted] and [Compiled] cannot both apply to the same function; a test that runs in both lanes takes neither")
				}
				pendingLane = lane
				pendingLaneReason = attribute.reason
			}
			continue
		}
		switch p.current().Kind {
		case lex.Identifier:
			if p.current().Lexeme == "template" {
				if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority || pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
					return ast.File{}, p.errorAtCurrent("attributes cannot apply to a template declaration")
				}
				p.advance()
				switch {
				case p.current().Kind == lex.KeywordRecord:
					record, err := p.parseRecordDeclWithTemplate(true)
					if err != nil {
						return ast.File{}, err
					}
					file.Records = append(file.Records, record)
				case p.current().Kind == lex.KeywordFn:
					function, err := p.parseFunctionDeclWithTemplate(true)
					if err != nil {
						return ast.File{}, err
					}
					file.Functions = append(file.Functions, function)
				case p.current().Kind == lex.KeywordFlow:
					flow, err := p.parseFlowDeclWithTemplate(true)
					if err != nil {
						return ast.File{}, err
					}
					file.Flows = append(file.Flows, flow)
				case p.current().Kind == lex.Identifier && p.current().Lexeme == "query":
					flow, err := p.parseQueryDeclWithTemplate(true)
					if err != nil {
						return ast.File{}, err
					}
					file.Flows = append(file.Flows, flow)
				default:
					return ast.File{}, p.errorAtCurrent("expected 'record', 'fn', 'flow', or 'query' after 'template'")
				}
				continue
			}
			if p.current().Lexeme == "query" {
				if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority {
					return ast.File{}, p.errorAtCurrent("Make attributes must apply to a function declaration")
				}
				if pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
					return ast.File{}, p.errorAtCurrent("test attributes cannot apply to a query declaration")
				}
				flow, err := p.parseQueryDecl()
				if err != nil {
					return ast.File{}, err
				}
				file.Flows = append(file.Flows, flow)
				continue
			}
			if p.current().Lexeme != "go" {
				return ast.File{}, p.errorAtCurrent("expected top-level declaration")
			}
			if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority || pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
				return ast.File{}, p.errorAtCurrent("attributes cannot apply to an OctGo import declaration")
			}
			function, err := p.parseGoImportDecl()
			if err != nil {
				return ast.File{}, err
			}
			file.Functions = append(file.Functions, function)
		case lex.KeywordConcept:
			if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority {
				return ast.File{}, p.errorAtCurrent("Make attributes must apply to a function declaration")
			}
			if pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
				return ast.File{}, p.errorAtCurrent("test attributes must apply to a function declaration")
			}
			conceptDecl, recordDecl, err := p.parseConceptDecl()
			if err != nil {
				return ast.File{}, err
			}
			if conceptDecl != nil {
				file.Concepts = append(file.Concepts, *conceptDecl)
			} else {
				file.Records = append(file.Records, *recordDecl)
			}
		case lex.KeywordRecord:
			if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority {
				return ast.File{}, p.errorAtCurrent("Make attributes must apply to a function declaration")
			}
			if pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
				return ast.File{}, p.errorAtCurrent("test attributes must apply to a function declaration")
			}
			record, err := p.parseRecordDecl()
			if err != nil {
				return ast.File{}, err
			}
			file.Records = append(file.Records, record)
		case lex.KeywordEnum:
			if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority {
				return ast.File{}, p.errorAtCurrent("Make attributes must apply to a function declaration")
			}
			if pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
				return ast.File{}, p.errorAtCurrent("test attributes must apply to a function declaration")
			}
			enumDecl, err := p.parseEnumDecl()
			if err != nil {
				return ast.File{}, err
			}
			file.Enums = append(file.Enums, enumDecl)
		case lex.KeywordLet:
			if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority || pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
				return ast.File{}, p.errorAtCurrent("attributes cannot apply to a package let declaration")
			}
			start := p.current()
			nameScope := p.enterNameScope()
			p.packageLetOpen = true
			stmt, err := p.parseLetStmt()
			p.packageLetOpen = false
			p.leaveNameScope(nameScope)
			if err != nil {
				return ast.File{}, err
			}
			binding := stmt.(ast.LetStmt)
			if binding.Name == "vector" || binding.Name == ast.OptionTypeName {
				return ast.File{}, p.errorAtToken(start, fmt.Sprintf("%q is reserved in package let declarations", binding.Name))
			}
			file.Lets = append(file.Lets, ast.PackageLetDecl{LetStmt: binding, SourcePath: src.Path, Line: start.Line, Column: start.Column})
		case lex.KeywordFn, lex.KeywordAsync:
			isAsync := p.match(lex.KeywordAsync)
			if isAsync && p.current().Kind != lex.KeywordFn {
				return ast.File{}, p.errorAtCurrent("expected 'fn' after 'async'")
			}
			function, err := p.parseFunctionDecl()
			if err != nil {
				return ast.File{}, err
			}
			function.IsAsync = isAsync
			function.IsTestFile = file.IsTest
			if pendingFact {
				if len(function.Parameters) != 0 {
					return ast.File{}, p.errorAtCurrent("[Fact] function must not declare parameters")
				}
				if function.ReturnType.Name != "Void" || function.ReturnType.IsArray || function.ReturnType.VectorOf != nil || function.ReturnType.MatrixOf != nil || function.ReturnType.HasUnit || function.ReturnType.Package != "" {
					return ast.File{}, p.errorAtCurrent("[Fact] function must return Void")
				}
				if len(pendingInlineData) > 0 {
					return ast.File{}, p.errorAtCurrent("[InlineData] cannot be used with [Fact]")
				}
				if pendingCycleTime != nil {
					return ast.File{}, p.errorAtCurrent("[CycleTime] is only valid on [Theory] functions")
				}
				function.IsFact = true
				function.Suites = append(function.Suites, pendingSuites...)
				pendingFact = false
				pendingSuites = pendingSuites[:0]
			}
			if pendingArtifact {
				if len(function.Parameters) != 0 {
					return ast.File{}, p.errorAtCurrent("[Artifact] function must not declare parameters")
				}
				if function.ReturnType.Name != "Void" || function.ReturnType.IsArray || function.ReturnType.VectorOf != nil || function.ReturnType.MatrixOf != nil || function.ReturnType.HasUnit || function.ReturnType.Package != "" {
					return ast.File{}, p.errorAtCurrent("[Artifact] function must return Void")
				}
				if len(pendingInlineData) > 0 {
					return ast.File{}, p.errorAtCurrent("[InlineData] cannot be used with [Artifact]")
				}
				if pendingCycleTime != nil {
					return ast.File{}, p.errorAtCurrent("[CycleTime] is only valid on [Theory] functions")
				}
				function.IsArtifact = true
				function.ArtifactCapabilityProvider = pendingArtifactCapabilityProvider
				function.Suites = append(function.Suites, pendingSuites...)
				pendingArtifact = false
				pendingArtifactCapabilityProvider = ""
				pendingSuites = pendingSuites[:0]
			}
			if pendingBenchmark {
				if len(function.Parameters) != 0 {
					return ast.File{}, p.errorAtCurrent("[Benchmark] function must not declare parameters")
				}
				if function.ReturnType.Name != "Void" || function.ReturnType.IsArray || function.ReturnType.VectorOf != nil || function.ReturnType.MatrixOf != nil || function.ReturnType.HasUnit || function.ReturnType.Package != "" {
					return ast.File{}, p.errorAtCurrent("[Benchmark] function must return Void")
				}
				if len(pendingInlineData) > 0 {
					return ast.File{}, p.errorAtCurrent("[InlineData] cannot be used with [Benchmark]")
				}
				if pendingCycleTime != nil {
					return ast.File{}, p.errorAtCurrent("[CycleTime] is only valid on [Theory] functions")
				}
				function.IsBenchmark = true
				function.Suites = append(function.Suites, pendingSuites...)
				pendingBenchmark = false
				pendingSuites = pendingSuites[:0]
			}
			if pendingTheory {
				// A theory is either rows of [InlineData] for its parameters,
				// or a single case with no parameters and a [CycleTime] of
				// its own.
				single := len(pendingInlineData) == 0 && pendingCycleTime != nil
				if len(function.Parameters) == 0 && !single {
					if len(pendingInlineData) == 0 {
						return ast.File{}, p.errorAtCurrent("[Theory] function must declare parameters with at least one [InlineData] row, or no parameters with a [CycleTime]")
					}
					return ast.File{}, p.errorAtCurrent("[Theory] function must declare at least one parameter")
				}
				if function.ReturnType.Name != "Void" || function.ReturnType.IsArray || function.ReturnType.VectorOf != nil || function.ReturnType.MatrixOf != nil || function.ReturnType.HasUnit || function.ReturnType.Package != "" {
					return ast.File{}, p.errorAtCurrent("[Theory] function must return Void")
				}
				if len(pendingInlineData) == 0 && len(function.Parameters) > 0 {
					return ast.File{}, p.errorAtCurrent("[Theory] function must declare at least one [InlineData] row")
				}
				function.IsTheory = true
				function.InlineData = append(function.InlineData, pendingInlineData...)
				function.Suites = append(function.Suites, pendingSuites...)
				function.CycleTime = pendingCycleTime
				pendingTheory = false
				pendingInlineData = pendingInlineData[:0]
				pendingSuites = pendingSuites[:0]
				pendingCycleTime = nil
			} else if len(pendingInlineData) > 0 {
				return ast.File{}, p.errorAtCurrent("[InlineData] must apply to a [Theory] function")
			} else if len(pendingSuites) > 0 {
				return ast.File{}, p.errorAtCurrent("[Suite] must apply to a [Fact], [Theory], [Artifact], or [Benchmark] function")
			} else if pendingCycleTime != nil {
				return ast.File{}, p.errorAtCurrent("[CycleTime] must apply to a [Theory] function")
			}
			if pendingLane != "" {
				if !function.IsFact && !function.IsTheory {
					return ast.File{}, p.errorAtCurrent("[Interpreted] and [Compiled] must apply to a [Fact] or [Theory] function")
				}
				function.TestLane = pendingLane
				function.TestLaneReason = pendingLaneReason
				pendingLane = ""
				pendingLaneReason = ""
			}
			if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority {
				function.IsMakeFile = file.IsMakeFile
				function.IsMakePlan = pendingMakePlan
				function.IsMakePure = pendingMakePure
				function.IsMakeNoWhile = pendingMakeNoWhile
				function.RequiresMakeAuthority = pendingRequiresMakeAuthority
				if pendingMakePlan {
					if function.Name != "Plan" {
						return ast.File{}, p.errorAtCurrent("[MakePlan] function must be named Plan")
					}
					if len(function.Parameters) != 0 {
						return ast.File{}, p.errorAtCurrent("[MakePlan] function must not declare parameters")
					}
					if !isMakePlanType(function.ReturnType) {
						return ast.File{}, p.errorAtCurrent("[MakePlan] function must return Make.Plan")
					}
				}
				if pendingMakeNoWhile && blockContainsWhile(function.Body) {
					return ast.File{}, p.errorAtCurrent("[NoWhile] function must not contain while statements")
				}
				pendingMakePlan = false
				pendingMakePure = false
				pendingMakeNoWhile = false
				pendingRequiresMakeAuthority = false
			} else {
				function.IsMakeFile = file.IsMakeFile
			}
			file.Functions = append(file.Functions, function)
		case lex.KeywordFlow:
			if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority {
				return ast.File{}, p.errorAtCurrent("Make attributes must apply to a function declaration")
			}
			if pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
				return ast.File{}, p.errorAtCurrent("test attributes must apply to a function declaration")
			}
			flow, err := p.parseFlowDecl()
			if err != nil {
				return ast.File{}, err
			}
			file.Flows = append(file.Flows, flow)
		default:
			return ast.File{}, p.errorAtCurrent("expected 'let', 'concept', 'record', 'enum', 'fn', 'async fn', 'flow', or 'query' at top level")
		}
	}
	if pendingFact || pendingTheory || pendingArtifact || pendingBenchmark || len(pendingInlineData) > 0 || len(pendingSuites) > 0 || pendingCycleTime != nil || pendingLane != "" {
		return ast.File{}, p.errorAtCurrent("test attributes must apply to a function declaration")
	}
	if pendingMakePlan || pendingMakePure || pendingMakeNoWhile || pendingRequiresMakeAuthority {
		return ast.File{}, p.errorAtCurrent("Make attributes must apply to a function declaration")
	}
	return file, nil
}

func (p *parser) parseProfileDecl(file *ast.File) error {
	for p.current().Kind == lex.Identifier && p.current().Lexeme == "profile" {
		profileToken := p.current()
		p.advance()
		name, err := p.expect(lex.Identifier, "expected profile name")
		if err != nil {
			return err
		}
		if file.Profile != "" {
			if file.Profile == name.Lexeme {
				return p.errorAtToken(profileToken, fmt.Sprintf("duplicate profile declaration '%s'", name.Lexeme))
			}
			return p.errorAtToken(profileToken, fmt.Sprintf("conflicting profile declarations '%s' and '%s'", file.Profile, name.Lexeme))
		}
		if name.Lexeme != "Verilog" {
			return p.errorAtToken(name, fmt.Sprintf("unknown profile '%s'; M0 supports only 'Verilog'", name.Lexeme))
		}
		file.Profile = name.Lexeme
	}
	return nil
}

// parseQueryDecl recognizes the deliberately bounded QUERY-M0 authoring form
// and immediately lowers it to an ordinary yielding flow. Query therefore adds
// no AST node, MIR node, or runtime object of its own.
//
//	query ReadyJobs(jobs: Job[], limit: Int) yields Job {
//	    filter IsReady
//	    map KeepJob
//	    take limit
//	}
//
// The first construction parameter is always the explicit source. Filter and
// map accept named top-level functions; take is optional and must be last.
func (p *parser) parseQueryDecl() (ast.FlowDecl, error) {
	return p.parseQueryDeclWithTemplate(false)
}

func (p *parser) parseQueryDeclWithTemplate(isTemplate bool) (ast.FlowDecl, error) {
	// Parameters are in scope for the body and no further.
	defer p.leaveNameScope(p.enterNameScope())
	queryToken, err := p.expect(lex.Identifier, "expected 'query' at top level")
	if err != nil {
		return ast.FlowDecl{}, err
	}
	if queryToken.Lexeme != "query" {
		return ast.FlowDecl{}, p.errorAtToken(queryToken, "expected 'query' at top level")
	}
	name, err := p.expect(lex.Identifier, "expected query name")
	if err != nil {
		return ast.FlowDecl{}, err
	}
	typeParameters, err := p.parseOptionalTypeParameters(isTemplate, name)
	if err != nil {
		return ast.FlowDecl{}, err
	}
	if _, err := p.expect(lex.LeftParen, "expected '(' after query name"); err != nil {
		return ast.FlowDecl{}, err
	}
	parameters, err := p.parseParameters()
	if err != nil {
		return ast.FlowDecl{}, err
	}
	if _, err := p.expect(lex.RightParen, "expected ')' after query parameter list"); err != nil {
		return ast.FlowDecl{}, err
	}
	if len(parameters) == 0 {
		return ast.FlowDecl{}, p.errorAtToken(name, "query requires an explicit source as its first parameter")
	}
	for _, parameter := range parameters {
		if parameter.Name == "board" || parameter.Name == "item" {
			return ast.FlowDecl{}, p.errorAtToken(name, fmt.Sprintf("query parameter name '%s' is reserved", parameter.Name))
		}
	}
	if p.current().Kind != lex.Identifier || p.current().Lexeme != "yields" {
		return ast.FlowDecl{}, p.errorAtCurrent("expected 'yields' and the query output type")
	}
	p.advance()
	yieldType, err := p.parseTypeRef()
	if err != nil {
		return ast.FlowDecl{}, err
	}
	if _, err := p.expect(lex.LeftBrace, "expected '{' after query signature"); err != nil {
		return ast.FlowDecl{}, err
	}

	var filterExpr ast.Expr
	var mapExpr ast.Expr
	var takeExpr ast.Expr
	stage := 0
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return ast.FlowDecl{}, p.errorAtCurrent("expected '}' to close query declaration")
		}
		clause, err := p.expect(lex.Identifier, "expected query clause 'filter', 'map', or 'take'")
		if err != nil {
			return ast.FlowDecl{}, err
		}
		switch clause.Lexeme {
		case "filter":
			if stage > 0 || filterExpr != nil {
				return ast.FlowDecl{}, p.errorAtToken(clause, "query filter must appear at most once and before map/take")
			}
			if p.match(lex.LeftBrace) {
				filterExpr, err = p.parseExpression()
				if err != nil {
					return ast.FlowDecl{}, err
				}
				if _, err := p.expect(lex.RightBrace, "expected '}' after query filter expression"); err != nil {
					return ast.FlowDecl{}, err
				}
			} else {
				predicate, err := p.expect(lex.Identifier, "query filter requires a named predicate or '{ expression }'")
				if err != nil {
					return ast.FlowDecl{}, err
				}
				filterExpr = ast.CallExpr{Callee: ast.IdentifierExpr{Name: predicate.Lexeme}, Arguments: []ast.Expr{ast.IdentifierExpr{Name: "item"}}}
			}
			stage = 1
		case "map":
			if stage > 1 || mapExpr != nil {
				return ast.FlowDecl{}, p.errorAtToken(clause, "query map must appear at most once and before take")
			}
			if p.match(lex.LeftBrace) {
				mapExpr, err = p.parseExpression()
				if err != nil {
					return ast.FlowDecl{}, err
				}
				if _, err := p.expect(lex.RightBrace, "expected '}' after query map expression"); err != nil {
					return ast.FlowDecl{}, err
				}
			} else {
				projection, err := p.expect(lex.Identifier, "query map requires a named projection or '{ expression }'")
				if err != nil {
					return ast.FlowDecl{}, err
				}
				mapExpr = ast.CallExpr{Callee: ast.IdentifierExpr{Name: projection.Lexeme}, Arguments: []ast.Expr{ast.IdentifierExpr{Name: "item"}}}
			}
			stage = 2
		case "take":
			if takeExpr != nil {
				return ast.FlowDecl{}, p.errorAtToken(clause, "query take may appear at most once")
			}
			takeExpr, err = p.parseExpression()
			if err != nil {
				return ast.FlowDecl{}, err
			}
			stage = 3
			if p.current().Kind != lex.RightBrace {
				return ast.FlowDecl{}, p.errorAtCurrent("query take must be the final clause")
			}
		default:
			return ast.FlowDecl{}, p.errorAtToken(clause, fmt.Sprintf("unsupported query clause '%s'; QUERY-M0 supports filter, map, and take", clause.Lexeme))
		}
	}
	p.advance()

	sourceName := parameters[0].Name
	board := ast.IdentifierExpr{Name: "board"}
	cursor := ast.FieldAccessExpr{Target: board, Field: "Cursor"}
	emitted := ast.FieldAccessExpr{Target: board, Field: "Emitted"}
	statements := make([]ast.Stmt, 0, 7)
	if takeExpr != nil {
		statements = append(statements, ast.IfStmt{
			Condition: ast.BinaryExpr{Left: emitted, Operator: ">=", Right: takeExpr},
			ThenBody:  ast.Block{Statements: []ast.Stmt{ast.ReturnStmt{}}},
		})
	}
	statements = append(statements,
		ast.IfStmt{
			Condition: ast.BinaryExpr{
				Left: cursor, Operator: ">=",
				Right: ast.CallExpr{Callee: ast.IdentifierExpr{Name: "Len"}, Arguments: []ast.Expr{ast.IdentifierExpr{Name: sourceName}}},
			},
			ThenBody: ast.Block{Statements: []ast.Stmt{ast.ReturnStmt{}}},
		},
		ast.LetStmt{
			Name:  "item",
			Value: ast.IndexExpr{Target: ast.IdentifierExpr{Name: sourceName}, Indices: []ast.Expr{cursor}},
		},
		ast.FieldAssignStmt{
			Target: "board", Field: "Cursor",
			Value: ast.BinaryExpr{Left: cursor, Operator: "+", Right: ast.IntegerLiteral{Value: "1"}},
		},
	)

	condition := ast.Expr(ast.BoolLiteral{Value: true})
	if filterExpr != nil {
		condition = filterExpr
	}
	projection := ast.Expr(ast.IdentifierExpr{Name: "item"})
	if mapExpr != nil {
		projection = mapExpr
	}
	statements = append(statements,
		ast.IfStmt{
			Condition: condition,
			ThenBody: ast.Block{Statements: []ast.Stmt{
				ast.FieldAssignStmt{Target: "board", Field: "Emitted", Value: ast.BinaryExpr{Left: emitted, Operator: "+", Right: ast.IntegerLiteral{Value: "1"}}},
				ast.YieldStmt{Value: projection},
			}},
		},
		ast.GotoStmt{Target: "Scan"},
	)

	return ast.FlowDecl{
		Name:           name.Lexeme,
		TypeParameters: typeParameters,
		IsTemplate:     isTemplate,
		Parameters:     parameters,
		YieldType:      &yieldType,
		ReturnType:     ast.TypeRef{Name: "Void"},
		Board: []ast.BoardField{
			{Name: "Cursor", Type: ast.TypeRef{Name: "Int"}},
			{Name: "Emitted", Type: ast.TypeRef{Name: "Int"}},
		},
		States:     []ast.StateDecl{{Name: "Scan", Body: ast.Block{Statements: statements}}},
		EntryState: "Scan",
	}, nil
}

func (p *parser) parseConceptDecl() (*ast.ConceptDecl, *ast.RecordDecl, error) {
	conceptToken, err := p.expect(lex.KeywordConcept, "expected 'concept'")
	if err != nil {
		return nil, nil, err
	}
	name, err := p.expect(lex.Identifier, "expected concept name")
	if err != nil {
		return nil, nil, err
	}
	if err := p.rejectBuiltinTypeName(name, "concept"); err != nil {
		return nil, nil, err
	}
	if p.match(lex.Assign) {
		target, err := p.parseTypeRef()
		if err != nil {
			return nil, nil, p.errorAtCurrent("invalid concept right-hand shape: expected a value type")
		}
		decl := &ast.ConceptDecl{Name: name.Lexeme, Target: target, Doc: p.docCommentAtLine(conceptToken.Line), Line: conceptToken.Line, Column: conceptToken.Column}
		if !p.match(lex.LeftBrace) {
			return decl, nil, nil
		}
		for p.current().Kind != lex.RightBrace {
			if p.current().Kind == lex.EOF {
				return nil, nil, p.errorAtCurrent("expected '}' to close refined concept declaration")
			}
			expr, err := p.parseExpression()
			if err != nil {
				return nil, nil, err
			}
			call, ok := expr.(ast.CallExpr)
			if !ok {
				return nil, nil, p.errorAtCurrent("refined concept bodies may contain only Require(condition[, explanation])")
			}
			callee, ok := call.Callee.(ast.IdentifierExpr)
			if !ok || callee.Name != "Require" {
				return nil, nil, p.errorAtCurrent("refined concept bodies may contain only Require(condition[, explanation])")
			}
			if len(call.Arguments) < 1 || len(call.Arguments) > 2 {
				return nil, nil, p.errorAtCurrent(fmt.Sprintf("refinement Require expects 1 or 2 arguments, got %d", len(call.Arguments)))
			}
			explanation := ""
			if len(call.Arguments) == 2 {
				literal, ok := call.Arguments[1].(ast.StringLiteralExpr)
				if !ok {
					return nil, nil, p.errorAtCurrent("refinement requirement explanation must be a String literal")
				}
				explanation = literal.Value
			}
			decl.Requirements = append(decl.Requirements, ast.RefinementRequirement{Condition: call.Arguments[0], Explanation: explanation, Line: call.Line, Column: call.Column})
		}
		p.advance()
		if len(decl.Requirements) == 0 {
			return nil, nil, p.errorAtToken(name, "refined concept must declare at least one Require")
		}
		return decl, nil, nil
	}
	if _, err := p.expect(lex.LeftBrace, "expected '=' or '{' after concept name"); err != nil {
		return nil, nil, err
	}
	fields := make([]ast.RecordField, 0)
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return nil, nil, p.errorAtCurrent("expected '}' to close record-shaped concept declaration")
		}
		fieldName, err := p.expectIdentifierLike("expected concept field name")
		if err != nil {
			return nil, nil, err
		}
		if _, err := p.expect(lex.Colon, "expected ':' after concept field name"); err != nil {
			return nil, nil, err
		}
		fieldType, err := p.parseTypeRef()
		if err != nil {
			return nil, nil, err
		}
		fields = append(fields, ast.RecordField{Name: fieldName.Lexeme, Type: fieldType, Doc: p.docCommentAtLine(fieldName.Line)})
	}
	p.advance()
	return nil, &ast.RecordDecl{Name: name.Lexeme, Fields: fields, Doc: p.docCommentAtLine(conceptToken.Line), IsConcept: true}, nil
}

func (p *parser) docCommentAtLine(line int) *ast.DocComment {
	doc, ok := p.docByLine[line]
	if !ok {
		return nil
	}
	docCopy := doc
	return &docCopy
}

func scanDocComments(src string) map[int]ast.DocComment {
	lines := strings.Split(src, "\n")
	attachments := make(map[int]ast.DocComment)
	for i := 0; i < len(lines); {
		trimmed := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(trimmed, "///") {
			i++
			continue
		}

		block := make([]string, 0, 4)
		for i < len(lines) {
			lineTrimmed := strings.TrimSpace(lines[i])
			if !strings.HasPrefix(lineTrimmed, "///") {
				break
			}
			block = append(block, strings.TrimSpace(strings.TrimPrefix(lineTrimmed, "///")))
			i++
		}

		if i >= len(lines) {
			break
		}
		next := strings.TrimSpace(lines[i])
		if next == "" || strings.HasPrefix(next, "//") {
			continue
		}
		attachments[i+1] = ast.DocComment{
			Lines:      block,
			Structured: extractDocSections(block),
		}
	}
	return attachments
}

func extractDocSections(lines []string) []ast.DocSection {
	sections := make([]ast.DocSection, 0, len(lines))
	for _, line := range lines {
		section, ok := parseDocSection(line)
		if !ok {
			continue
		}
		sections = append(sections, section)
	}
	return sections
}

func parseDocSection(line string) (ast.DocSection, bool) {
	keywords := []string{"Param ", "Returns:", "Units:", "Remarks:", "Example:"}
	for _, keyword := range keywords {
		if !strings.HasPrefix(line, keyword) {
			continue
		}
		switch keyword {
		case "Param ":
			remainder := strings.TrimSpace(strings.TrimPrefix(line, "Param "))
			colonIdx := strings.Index(remainder, ":")
			if colonIdx < 0 {
				return ast.DocSection{Keyword: "Param", Target: remainder}, true
			}
			return ast.DocSection{
				Keyword: "Param",
				Target:  strings.TrimSpace(remainder[:colonIdx]),
				Text:    strings.TrimSpace(remainder[colonIdx+1:]),
			}, true
		default:
			return ast.DocSection{
				Keyword: strings.TrimSuffix(keyword, ":"),
				Text:    strings.TrimSpace(strings.TrimPrefix(line, keyword)),
			}, true
		}
	}
	return ast.DocSection{}, false
}

type makeAttribute struct {
	kind string
}

func (p *parser) parseMakeAttribute() (makeAttribute, error) {
	if _, err := p.expect(lex.LeftBracket, "expected '['"); err != nil {
		return makeAttribute{}, err
	}
	name, err := p.expect(lex.Identifier, "expected attribute name")
	if err != nil {
		return makeAttribute{}, err
	}
	switch name.Lexeme {
	case "MakePlan", "Pure", "NoWhile", "RequiresAuthority":
		if p.current().Kind == lex.LeftParen {
			return makeAttribute{}, p.errorAtCurrent(fmt.Sprintf("Make attribute [%s] does not accept a payload", name.Lexeme))
		}
		if _, err := p.expect(lex.RightBracket, "expected ']' after attribute"); err != nil {
			return makeAttribute{}, err
		}
		return makeAttribute{kind: name.Lexeme}, nil
	default:
		return makeAttribute{}, p.errorAtToken(name, fmt.Sprintf("unsupported Make attribute [%s]", name.Lexeme))
	}
}

func isMakePlanType(typeRef ast.TypeRef) bool {
	return typeRef.Package == "Make" && typeRef.Name == "Plan" && !typeRef.IsArray && typeRef.VectorOf == nil && typeRef.MatrixOf == nil && !typeRef.HasUnit && typeRef.Function == nil && len(typeRef.TupleOf) == 0
}

func blockContainsWhile(block ast.Block) bool {
	for _, stmt := range block.Statements {
		if stmtContainsWhile(stmt) {
			return true
		}
	}
	return false
}

func stmtContainsWhile(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case ast.WhileStmt:
		return true
	case ast.ForStmt:
		return blockContainsWhile(s.Body)
	case ast.IfStmt:
		return blockContainsWhile(s.ThenBody) || (s.ElseBody != nil && blockContainsWhile(*s.ElseBody))
	case ast.MatchStmt:
		return blockContainsWhile(s.OkBody) || blockContainsWhile(s.ErrBody)
	case ast.PrometheusStmt:
		return blockContainsWhile(s.Body)
	default:
		return false
	}
}

type testAttribute struct {
	kind      string
	reason    string
	values    []ast.Expr
	value     ast.Expr
	suiteName string
	provider  string
}

func (p *parser) parseTestAttribute() (testAttribute, error) {
	if _, err := p.expect(lex.LeftBracket, "expected '['"); err != nil {
		return testAttribute{}, err
	}
	name, err := p.expect(lex.Identifier, "expected attribute name")
	if err != nil {
		return testAttribute{}, err
	}
	switch name.Lexeme {
	case "Fact", "Theory", "Benchmark":
		if _, err := p.expect(lex.RightBracket, "expected ']' after attribute"); err != nil {
			return testAttribute{}, err
		}
		return testAttribute{kind: name.Lexeme}, nil
	case "Artifact":
		provider := ""
		if p.match(lex.LeftParen) {
			providerToken, err := p.expect(lex.Identifier, "[Artifact] capability provider must be a package-local function name")
			if err != nil {
				return testAttribute{}, err
			}
			provider = providerToken.Lexeme
			if _, err := p.expect(lex.RightParen, "expected ')' after [Artifact] capability provider"); err != nil {
				return testAttribute{}, err
			}
		}
		if _, err := p.expect(lex.RightBracket, "expected ']' after attribute"); err != nil {
			return testAttribute{}, err
		}
		return testAttribute{kind: name.Lexeme, provider: provider}, nil
	case "InlineData":
		if _, err := p.expect(lex.LeftParen, "expected '(' after InlineData"); err != nil {
			return testAttribute{}, err
		}
		values := make([]ast.Expr, 0)
		if p.current().Kind != lex.RightParen {
			for {
				value, err := p.parseExpression()
				if err != nil {
					return testAttribute{}, err
				}
				if !isInlineDataValueExpr(value) {
					return testAttribute{}, p.errorAtCurrent("[InlineData] supports only scalar literals and enum values in M24b")
				}
				values = append(values, value)
				if p.current().Kind != lex.Comma {
					break
				}
				p.advance()
			}
		}
		if _, err := p.expect(lex.RightParen, "expected ')' after InlineData arguments"); err != nil {
			return testAttribute{}, err
		}
		if _, err := p.expect(lex.RightBracket, "expected ']' after attribute"); err != nil {
			return testAttribute{}, err
		}
		return testAttribute{kind: "InlineData", values: values}, nil
	case "CycleTime":
		if _, err := p.expect(lex.LeftParen, "expected '(' after CycleTime"); err != nil {
			return testAttribute{}, err
		}
		value, err := p.parseExpression()
		if err != nil {
			return testAttribute{}, err
		}
		if _, err := p.expect(lex.RightParen, "expected ')' after CycleTime argument"); err != nil {
			return testAttribute{}, err
		}
		if _, err := p.expect(lex.RightBracket, "expected ']' after attribute"); err != nil {
			return testAttribute{}, err
		}
		return testAttribute{kind: "CycleTime", value: value}, nil
	case "Suite":
		if _, err := p.expect(lex.LeftParen, "expected '(' after Suite"); err != nil {
			return testAttribute{}, err
		}
		value, err := p.parseExpression()
		if err != nil {
			return testAttribute{}, err
		}
		stringLiteral, ok := value.(ast.StringLiteralExpr)
		if !ok || strings.TrimSpace(stringLiteral.Value) == "" {
			return testAttribute{}, p.errorAtCurrent("[Suite] requires a non-empty string literal")
		}
		if _, err := p.expect(lex.RightParen, "expected ')' after Suite argument"); err != nil {
			return testAttribute{}, err
		}
		if _, err := p.expect(lex.RightBracket, "expected ']' after attribute"); err != nil {
			return testAttribute{}, err
		}
		return testAttribute{kind: "Suite", suiteName: strings.TrimSpace(stringLiteral.Value)}, nil
	case "Interpreted", "Compiled":
		// A lane restriction states why. Without the reason it would be a
		// way to hide a failure in the other lane.
		requirement := fmt.Sprintf("[%s] requires a reason: [%s(\"why this test belongs to one lane\")]", name.Lexeme, name.Lexeme)
		if p.current().Kind != lex.LeftParen {
			return testAttribute{}, p.errorAtCurrent(requirement)
		}
		p.advance()
		if p.current().Kind != lex.StringLiteral || strings.TrimSpace(p.current().Lexeme) == "" {
			return testAttribute{}, p.errorAtCurrent(requirement)
		}
		reason := strings.TrimSpace(p.current().Lexeme)
		p.advance()
		if _, err := p.expect(lex.RightParen, fmt.Sprintf("expected ')' after [%s] reason", name.Lexeme)); err != nil {
			return testAttribute{}, err
		}
		if _, err := p.expect(lex.RightBracket, "expected ']' after attribute"); err != nil {
			return testAttribute{}, err
		}
		return testAttribute{kind: name.Lexeme, reason: reason}, nil
	default:
		return testAttribute{}, p.errorAtToken(name, fmt.Sprintf("unsupported attribute [%s]", name.Lexeme))
	}
}

func isInlineDataValueExpr(expr ast.Expr) bool {
	switch expr.(type) {
	case ast.IntegerLiteral, ast.FloatLiteral, ast.BoolLiteral, ast.StringLiteralExpr, ast.FieldAccessExpr:
		return true
	default:
		return false
	}
}

func (p *parser) parseRecordDecl() (ast.RecordDecl, error) {
	return p.parseRecordDeclWithTemplate(false)
}

func (p *parser) parseRecordDeclWithTemplate(isTemplate bool) (ast.RecordDecl, error) {
	recordToken, err := p.expect(lex.KeywordRecord, "expected 'record'")
	if err != nil {
		return ast.RecordDecl{}, err
	}
	isTable := false
	if p.current().Kind == lex.Identifier && p.current().Lexeme == "table" {
		isTable = true
		p.advance()
	}
	name, err := p.expect(lex.Identifier, "expected record name")
	if err != nil {
		return ast.RecordDecl{}, err
	}
	if err := p.rejectBuiltinTypeName(name, "record"); err != nil {
		return ast.RecordDecl{}, err
	}
	typeParameters, err := p.parseOptionalTypeParameters(isTemplate, name)
	if err != nil {
		return ast.RecordDecl{}, err
	}
	if _, err := p.expect(lex.LeftBrace, "expected '{' after record name"); err != nil {
		return ast.RecordDecl{}, err
	}

	var fields []ast.RecordField
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return ast.RecordDecl{}, p.errorAtCurrent("expected '}' to close record declaration")
		}
		fieldName, err := p.expectIdentifierLike("expected record field name")
		if err != nil {
			return ast.RecordDecl{}, err
		}
		if _, err := p.expect(lex.Colon, "expected ':' after record field name"); err != nil {
			return ast.RecordDecl{}, err
		}
		fieldType, err := p.parseTypeRef()
		if err != nil {
			return ast.RecordDecl{}, err
		}
		fields = append(fields, ast.RecordField{
			Name: fieldName.Lexeme,
			Type: fieldType,
			Doc:  p.docCommentAtLine(fieldName.Line),
		})
	}
	p.advance()

	return ast.RecordDecl{
		Name:           name.Lexeme,
		TypeParameters: typeParameters,
		IsTemplate:     isTemplate,
		Fields:         fields,
		Doc:            p.docCommentAtLine(recordToken.Line),
		IsTable:        isTable,
	}, nil
}

func (p *parser) parseEnumDecl() (ast.EnumDecl, error) {
	enumToken, err := p.expect(lex.KeywordEnum, "expected 'enum'")
	if err != nil {
		return ast.EnumDecl{}, err
	}
	name, err := p.expect(lex.Identifier, "expected enum name")
	if err != nil {
		return ast.EnumDecl{}, err
	}
	if err := p.rejectBuiltinTypeName(name, "enum"); err != nil {
		return ast.EnumDecl{}, err
	}
	if _, err := p.expect(lex.LeftBrace, "expected '{' after enum name"); err != nil {
		return ast.EnumDecl{}, err
	}

	var variants []ast.EnumVariantDecl
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return ast.EnumDecl{}, p.errorAtCurrent("expected '}' to close enum declaration")
		}
		variant, err := p.expect(lex.Identifier, "expected enum variant name")
		if err != nil {
			return ast.EnumDecl{}, err
		}
		var payload *ast.TypeRef
		if p.match(lex.LeftParen) {
			payloadType, err := p.parseTypeRef()
			if err != nil {
				return ast.EnumDecl{}, err
			}
			if _, err := p.expect(lex.RightParen, "expected ')' after enum variant payload type"); err != nil {
				return ast.EnumDecl{}, err
			}
			payload = &payloadType
		}
		variants = append(variants, ast.EnumVariantDecl{Name: variant.Lexeme, Payload: payload})
	}
	p.advance()

	return ast.EnumDecl{
		Name:     name.Lexeme,
		Variants: variants,
		Doc:      p.docCommentAtLine(enumToken.Line),
	}, nil
}

func (p *parser) parseFunctionDecl() (ast.FunctionDecl, error) {
	return p.parseFunctionDeclWithTemplate(false)
}

func (p *parser) parseFunctionDeclWithTemplate(isTemplate bool) (ast.FunctionDecl, error) {
	// Parameters are in scope for the body and no further.
	defer p.leaveNameScope(p.enterNameScope())
	fnToken, err := p.expect(lex.KeywordFn, "expected 'fn' at top level")
	if err != nil {
		return ast.FunctionDecl{}, err
	}

	name, err := p.expect(lex.Identifier, "expected function name")
	if err != nil {
		return ast.FunctionDecl{}, err
	}
	if err := p.rejectBuiltinTypeName(name, "function"); err != nil {
		return ast.FunctionDecl{}, err
	}

	typeParameters, err := p.parseOptionalTypeParameters(isTemplate, name)
	if err != nil {
		return ast.FunctionDecl{}, err
	}
	if _, err := p.expect(lex.LeftParen, "expected '(' after function name"); err != nil {
		return ast.FunctionDecl{}, err
	}

	parameters, err := p.parseParameters()
	if err != nil {
		return ast.FunctionDecl{}, err
	}

	if _, err := p.expect(lex.RightParen, "expected ')' after parameter list"); err != nil {
		return ast.FunctionDecl{}, err
	}
	if _, err := p.expect(lex.Arrow, "expected arrow before return type"); err != nil {
		return ast.FunctionDecl{}, err
	}

	returnType, err := p.parseTypeRef()
	if err != nil {
		return ast.FunctionDecl{}, err
	}

	function := ast.FunctionDecl{
		Name:           name.Lexeme,
		TypeParameters: typeParameters,
		IsTemplate:     isTemplate,
		Doc:            p.docCommentAtLine(fnToken.Line),
		SourcePath:     p.sourcePath,
		Parameters:     parameters,
		ReturnType:     returnType,
	}
	if p.match(lex.Bang) {
		errorType, err := p.parseTypeRef()
		if err != nil {
			return ast.FunctionDecl{}, err
		}
		function.IsFallible = true
		function.ErrorType = errorType
	}

	body, err := p.parseBlock()
	if err != nil {
		return ast.FunctionDecl{}, err
	}
	function.Body = body

	return function, nil
}

func (p *parser) parseGoImportDecl() (ast.FunctionDecl, error) {
	// Parameters are in scope for the body and no further.
	defer p.leaveNameScope(p.enterNameScope())
	goToken, err := p.expect(lex.Identifier, "expected 'go' at top level")
	if err != nil {
		return ast.FunctionDecl{}, err
	}
	if goToken.Lexeme != "go" {
		return ast.FunctionDecl{}, p.errorAtCurrent("expected 'go fn' import declaration")
	}
	if !strings.HasSuffix(strings.ToLower(p.sourcePath), ".contracts.oct") {
		return ast.FunctionDecl{}, p.errorAtCurrent("'go fn' declarations are only valid in OctGo *.contracts.oct companions")
	}
	if _, err := p.expect(lex.KeywordFn, "expected 'fn' after 'go'"); err != nil {
		return ast.FunctionDecl{}, err
	}
	name, err := p.expect(lex.Identifier, "expected imported Go function name")
	if err != nil {
		return ast.FunctionDecl{}, err
	}
	if _, err := p.expect(lex.LeftParen, "expected '(' after imported Go function name"); err != nil {
		return ast.FunctionDecl{}, err
	}
	parameters, err := p.parseParameters()
	if err != nil {
		return ast.FunctionDecl{}, err
	}
	if _, err := p.expect(lex.RightParen, "expected ')' after parameter list"); err != nil {
		return ast.FunctionDecl{}, err
	}
	if _, err := p.expect(lex.Arrow, "expected arrow before return type"); err != nil {
		return ast.FunctionDecl{}, err
	}
	returnType, err := p.parseTypeRef()
	if err != nil {
		return ast.FunctionDecl{}, err
	}
	if p.current().Kind == lex.Bang {
		return ast.FunctionDecl{}, p.errorAtCurrent("OctGo imports cannot be fallible")
	}
	return ast.FunctionDecl{
		Name:       name.Lexeme,
		Doc:        p.docCommentAtLine(goToken.Line),
		SourcePath: p.sourcePath,
		IsGoImport: true,
		Parameters: parameters,
		ReturnType: returnType,
	}, nil
}

func (p *parser) parseFlowDecl() (ast.FlowDecl, error) {
	return p.parseFlowDeclWithTemplate(false)
}

func (p *parser) parseFlowDeclWithTemplate(isTemplate bool) (ast.FlowDecl, error) {
	// Parameters are in scope for the body and no further.
	defer p.leaveNameScope(p.enterNameScope())
	if _, err := p.expect(lex.KeywordFlow, "expected 'flow' at top level"); err != nil {
		return ast.FlowDecl{}, err
	}
	name, err := p.expect(lex.Identifier, "expected flow name")
	if err != nil {
		return ast.FlowDecl{}, err
	}
	if err := p.rejectBuiltinTypeName(name, "flow"); err != nil {
		return ast.FlowDecl{}, err
	}
	typeParameters, err := p.parseOptionalTypeParameters(isTemplate, name)
	if err != nil {
		return ast.FlowDecl{}, err
	}
	if _, err := p.expect(lex.LeftParen, "expected '(' after flow name"); err != nil {
		return ast.FlowDecl{}, err
	}
	parameters, err := p.parseParameters()
	if err != nil {
		return ast.FlowDecl{}, err
	}
	if _, err := p.expect(lex.RightParen, "expected ')' after parameter list"); err != nil {
		return ast.FlowDecl{}, err
	}
	var turnInput *ast.Parameter
	if p.current().Kind == lex.Identifier && p.current().Lexeme == "accepts" {
		p.advance()
		inputName, err := p.expect(lex.Identifier, "expected turn input name after 'accepts'")
		if err != nil {
			return ast.FlowDecl{}, err
		}
		if _, err := p.expect(lex.Colon, "expected ':' after turn input name"); err != nil {
			return ast.FlowDecl{}, err
		}
		inputType, err := p.parseTypeRef()
		if err != nil {
			return ast.FlowDecl{}, err
		}
		turnInput = &ast.Parameter{Name: inputName.Lexeme, Type: inputType}
	}
	var yieldType *ast.TypeRef
	if p.current().Kind == lex.Identifier && p.current().Lexeme == "yields" {
		p.advance()
		parsed, err := p.parseTypeRef()
		if err != nil {
			return ast.FlowDecl{}, err
		}
		yieldType = &parsed
	}
	if _, err := p.expect(lex.Arrow, "expected arrow before return type"); err != nil {
		return ast.FlowDecl{}, err
	}
	returnType, err := p.parseTypeRef()
	if err != nil {
		return ast.FlowDecl{}, err
	}
	if _, err := p.expect(lex.LeftBrace, "expected '{' after flow signature"); err != nil {
		return ast.FlowDecl{}, err
	}
	boardFields := make([]ast.BoardField, 0)
	if p.current().Kind == lex.Identifier && p.current().Lexeme == "board" {
		p.advance()
		if _, err := p.expect(lex.LeftBrace, "expected '{' after 'board'"); err != nil {
			return ast.FlowDecl{}, err
		}
		for p.current().Kind != lex.RightBrace {
			if p.current().Kind == lex.EOF {
				return ast.FlowDecl{}, p.errorAtCurrent("expected '}' to close board declaration")
			}
			fieldName, err := p.expect(lex.Identifier, "expected board field name")
			if err != nil {
				return ast.FlowDecl{}, err
			}
			if _, err := p.expect(lex.Colon, "expected ':' after board field name"); err != nil {
				return ast.FlowDecl{}, err
			}
			fieldType, err := p.parseTypeRef()
			if err != nil {
				return ast.FlowDecl{}, err
			}
			boardFields = append(boardFields, ast.BoardField{Name: fieldName.Lexeme, Type: fieldType})
		}
		p.advance()
	}
	states := make([]ast.StateDecl, 0)
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return ast.FlowDecl{}, p.errorAtCurrent("expected '}' to close flow declaration")
		}
		stateDecl, err := p.parseStateDecl()
		if err != nil {
			return ast.FlowDecl{}, err
		}
		states = append(states, stateDecl)
	}
	p.advance()
	flow := ast.FlowDecl{Name: name.Lexeme, TypeParameters: typeParameters, IsTemplate: isTemplate, Parameters: parameters, TurnInput: turnInput, YieldType: yieldType, ReturnType: returnType, Board: boardFields, States: states}
	if len(states) > 0 {
		flow.EntryState = states[0].Name
	}
	return flow, nil
}

func (p *parser) parseStateDecl() (ast.StateDecl, error) {
	if _, err := p.expect(lex.KeywordState, "expected 'state' declaration inside flow"); err != nil {
		return ast.StateDecl{}, err
	}
	name, err := p.expect(lex.Identifier, "expected state name")
	if err != nil {
		return ast.StateDecl{}, err
	}
	body, err := p.parseBlock()
	if err != nil {
		return ast.StateDecl{}, err
	}
	return ast.StateDecl{Name: name.Lexeme, Body: body}, nil
}

func (p *parser) parseParameters() ([]ast.Parameter, error) {
	if p.current().Kind == lex.RightParen {
		return nil, nil
	}

	var parameters []ast.Parameter
	for {
		name, err := p.expectIdentifierLike("expected parameter name")
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(lex.Colon, "expected ':' after parameter name"); err != nil {
			return nil, err
		}
		typeRef, err := p.parseTypeRef()
		if err != nil {
			return nil, err
		}
		parameters = append(parameters, ast.Parameter{Name: name.Lexeme, Type: typeRef})
		p.bindValueName(name.Lexeme)

		if !p.match(lex.Comma) {
			break
		}
	}

	return parameters, nil
}

func (p *parser) parseOptionalTypeParameters(required bool, name lex.Token) ([]string, error) {
	if !required && p.current().Kind == lex.LeftAngle {
		return nil, p.errorAtToken(name, "type parameters require a 'template' declaration")
	}
	if !p.match(lex.LeftAngle) {
		if required {
			return nil, p.errorAtToken(name, "template declaration requires at least one type parameter")
		}
		return nil, nil
	}
	parameters := make([]string, 0, 2)
	seen := map[string]struct{}{}
	for {
		parameter, err := p.expect(lex.Identifier, "expected type parameter name")
		if err != nil {
			return nil, err
		}
		if _, exists := seen[parameter.Lexeme]; exists {
			return nil, p.errorAtToken(parameter, fmt.Sprintf("duplicate type parameter '%s'", parameter.Lexeme))
		}
		seen[parameter.Lexeme] = struct{}{}
		parameters = append(parameters, parameter.Lexeme)
		if !p.match(lex.Comma) {
			break
		}
	}
	if _, err := p.expectTypeClose("expected '>' after type parameters"); err != nil {
		return nil, err
	}
	return parameters, nil
}

func (p *parser) parseTypeRef() (ast.TypeRef, error) {
	if p.match(lex.LeftParen) {
		return ast.TypeRef{}, p.errorAtCurrent("tuple types are not supported; use records for heterogeneous values")
	}

	if p.current().Kind == lex.KeywordFn {
		p.advance()
		if _, err := p.expect(lex.LeftParen, "expected '(' after 'fn' in function type"); err != nil {
			return ast.TypeRef{}, err
		}
		parameters := make([]ast.TypeRef, 0)
		if p.current().Kind != lex.RightParen {
			for {
				parameterType, err := p.parseTypeRef()
				if err != nil {
					return ast.TypeRef{}, err
				}
				parameters = append(parameters, parameterType)
				if !p.match(lex.Comma) {
					break
				}
			}
		}
		if _, err := p.expect(lex.RightParen, "expected ')' after function type parameter list"); err != nil {
			return ast.TypeRef{}, err
		}
		if _, err := p.expect(lex.Arrow, "expected arrow in function type"); err != nil {
			return ast.TypeRef{}, err
		}
		returnType, err := p.parseTypeRef()
		if err != nil {
			return ast.TypeRef{}, err
		}
		functionType := ast.FunctionTypeRef{Parameters: parameters, ReturnType: returnType}
		if p.match(lex.Bang) {
			errorType, err := p.parseTypeRef()
			if err != nil {
				return ast.TypeRef{}, err
			}
			functionType.IsFallible = true
			functionType.ErrorType = &errorType
		}
		return ast.TypeRef{Function: &functionType}, nil
	}

	token, err := p.expect(lex.Identifier, "expected type name")
	if err != nil {
		return ast.TypeRef{}, err
	}
	var typeRef ast.TypeRef
	if token.Lexeme == "Vector" || token.Lexeme == "Matrix" {
		container := token.Lexeme
		if _, err := p.expect(lex.LeftAngle, fmt.Sprintf("expected '<' after %s", container)); err != nil {
			return ast.TypeRef{}, err
		}
		elementType, err := p.parseTypeRef()
		if err != nil {
			return ast.TypeRef{}, err
		}
		if _, err := p.expectTypeClose(fmt.Sprintf("expected '>' after %s element type", container)); err != nil {
			return ast.TypeRef{}, err
		}
		if container == "Vector" {
			typeRef = ast.TypeRef{VectorOf: &elementType}
		} else {
			typeRef = ast.TypeRef{MatrixOf: &elementType}
		}
	} else {
		typeRef = ast.TypeRef{Name: token.Lexeme}
	}
	if typeRef.VectorOf == nil && typeRef.MatrixOf == nil && p.match(lex.Dot) {
		typeName, err := p.expect(lex.Identifier, "expected type name after '.'")
		if err != nil {
			return ast.TypeRef{}, err
		}
		typeRef.Package = token.Lexeme
		typeRef.Name = typeName.Lexeme
	}
	if typeRef.VectorOf == nil && typeRef.MatrixOf == nil && p.match(lex.LeftAngle) {
		if typeRef.Package == "" && isBuiltinDimensionSpelling(typeRef.Name) {
			dim, err := p.parseDimensionSpec()
			if err != nil {
				return ast.TypeRef{}, err
			}
			if _, err := p.expectTypeClose("expected '>' after dimension qualifier"); err != nil {
				return ast.TypeRef{}, err
			}
			typeRef.Dimension = dim
			typeRef.HasUnit = true
		} else {
			for {
				argument, err := p.parseTypeRef()
				if err != nil {
					return ast.TypeRef{}, err
				}
				typeRef.TypeArguments = append(typeRef.TypeArguments, argument)
				if !p.match(lex.Comma) {
					break
				}
			}
			if _, err := p.expectTypeClose("expected '>' after type arguments"); err != nil {
				return ast.TypeRef{}, err
			}
		}
	}
	for p.match(lex.LeftBracket) {
		if _, err := p.expect(lex.RightBracket, "expected ']' after '[' in array type"); err != nil {
			return ast.TypeRef{}, err
		}
		typeRef.ArrayDepth++
	}
	typeRef.IsArray = typeRef.ArrayDepth > 0

	return typeRef, nil
}

func isBuiltinDimensionSpelling(name string) bool {
	switch name {
	case "Int", "Float", "Complex", "Bool", "String", "Bytes", "Range", "Void", "Error", "Index":
		return true
	default:
		return false
	}
}

func (p *parser) parseBlock() (ast.Block, error) {
	if _, err := p.expect(lex.LeftBrace, "expected '{' to start block"); err != nil {
		return ast.Block{}, err
	}
	defer p.leaveNameScope(p.enterNameScope())

	var statements []ast.Stmt
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return ast.Block{}, p.errorAtCurrent("expected '}' to close block")
		}
		statement, err := p.parseStatement()
		if err != nil {
			return ast.Block{}, err
		}
		statements = append(statements, statement)
	}
	p.advance()

	return ast.Block{Statements: statements}, nil
}

func (p *parser) parseStatement() (ast.Stmt, error) {
	switch p.current().Kind {
	case lex.KeywordLet:
		return p.parseLetStmt()
	case lex.KeywordVar:
		return p.parseVarStmt()
	case lex.KeywordReturn:
		return p.parseReturnStmt()
	case lex.KeywordFor:
		return p.parseForStmt()
	case lex.KeywordMatch:
		return p.parseMatchStmt()
	case lex.KeywordIf:
		return p.parseIfStmt()
	case lex.KeywordWhile:
		return p.parseWhileStmt()
	case lex.KeywordPrometheus:
		return p.parsePrometheusStmt()
	case lex.KeywordGoto:
		return p.parseGotoStmt()
	case lex.KeywordSuspend:
		return p.parseSuspendStmt()
	case lex.KeywordYield:
		p.advance()
		value, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		return ast.YieldStmt{Value: value}, nil
	case lex.KeywordRemember:
		return p.parseRememberStmt()
	case lex.KeywordResume:
		return p.parseResumeStmt()
	case lex.KeywordWhen:
		return p.parseWhenStmt()
	default:
		if p.current().Kind == lex.Identifier {
			switch p.current().Lexeme {
			case "continue":
				return nil, p.errorAtCurrent("`continue` is not a loop-control keyword in Oct. Use a guard condition for simple loops, or Loop.Advance(state) with explicit Loop state helpers.")
			case "break":
				return nil, p.errorAtCurrent("`break` is not a loop-control keyword in Oct. Put the stop condition in the loop condition, or use Loop.Stop(state) with explicit Loop state helpers.")
			}
		}
		if p.isIdentifierLike(p.current().Kind) {
			if stmt, handled, err := p.tryParseIdentifierLeadingAssignment(); err != nil {
				return nil, err
			} else if handled {
				return stmt, nil
			}
		}
		if p.isExpressionStart(p.current().Kind) {
			return p.parseExprStmt()
		}
		if p.current().Kind == lex.Ellipsis {
			return nil, p.errorAtCurrent(ellipsisMisplaced)
		}
		return nil, p.errorAtCurrent("expected statement")
	}
}

func (p *parser) parsePrometheusStmt() (ast.Stmt, error) {
	p.advance()
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	return ast.PrometheusStmt{Body: body}, nil
}

func (p *parser) parseWhenStmt() (ast.Stmt, error) {
	p.advance()
	if _, err := p.expect(lex.LeftBrace, "expected '{' after 'when'"); err != nil {
		return nil, err
	}

	cases := make([]ast.WhenCase, 0)
	var elseAction ast.WhenAction
	hasElse := false
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return nil, p.errorAtCurrent("expected '}' to close when")
		}
		switch p.current().Kind {
		case lex.KeywordCase:
			if hasElse {
				return nil, p.errorAtCurrent("case arms must come before else arm")
			}
			p.advance()
			condition, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(lex.Arrow, "expected arrow after case condition"); err != nil {
				return nil, err
			}
			action, err := p.parseWhenAction()
			if err != nil {
				return nil, err
			}
			cases = append(cases, ast.WhenCase{Condition: condition, Action: action})
		case lex.KeywordElse:
			if hasElse {
				return nil, p.errorAtCurrent("when can only have one else arm")
			}
			p.advance()
			if _, err := p.expect(lex.Arrow, "expected arrow after else"); err != nil {
				return nil, err
			}
			action, err := p.parseWhenAction()
			if err != nil {
				return nil, err
			}
			elseAction = action
			hasElse = true
		default:
			return nil, p.errorAtCurrent("expected 'case' or 'else' in when")
		}
	}
	p.advance()
	return ast.WhenStmt{Cases: cases, Else: elseAction}, nil
}

func (p *parser) parseWhenAction() (ast.WhenAction, error) {
	if p.current().Kind == lex.LeftBrace {
		block, err := p.parseBlock()
		if err != nil {
			return nil, err
		}
		return ast.WhenBlockAction{Statements: block.Statements}, nil
	}
	switch p.current().Kind {
	case lex.KeywordGoto:
		p.advance()
		target, err := p.expect(lex.Identifier, "expected state name after 'goto'")
		if err != nil {
			return nil, err
		}
		return ast.WhenGotoAction{Target: target.Lexeme}, nil
	case lex.KeywordSuspend:
		p.advance()
		return ast.WhenSuspendAction{}, nil
	case lex.KeywordReturn:
		p.advance()
		value, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		return ast.WhenReturnAction{Value: value}, nil
	default:
		return nil, p.errorAtCurrent("expected 'goto', 'suspend', or 'return' in when branch")
	}
}

func (p *parser) parseGotoStmt() (ast.Stmt, error) {
	p.advance()
	target, err := p.expect(lex.Identifier, "expected state name after 'goto'")
	if err != nil {
		return nil, err
	}
	return ast.GotoStmt{Target: target.Lexeme}, nil
}

func (p *parser) parseSuspendStmt() (ast.Stmt, error) {
	p.advance()
	return ast.SuspendStmt{}, nil
}

func (p *parser) parseRememberStmt() (ast.Stmt, error) {
	p.advance()
	return ast.RememberStmt{}, nil
}

func (p *parser) parseResumeStmt() (ast.Stmt, error) {
	p.advance()
	return ast.ResumeStmt{}, nil
}

func (p *parser) parseLetStmt() (ast.Stmt, error) {
	p.advance()
	name, err := p.expectIdentifierLike("expected identifier after 'let'")
	if err != nil {
		return nil, err
	}
	var typeHint *ast.TypeRef
	if p.match(lex.Colon) {
		parsedType, typeErr := p.parseTypeRef()
		if typeErr != nil {
			return nil, typeErr
		}
		typeHint = &parsedType
	}
	if _, err := p.expect(lex.Assign, "expected '=' after binding name"); err != nil {
		return nil, err
	}
	value, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	// The name is bound after its initializer: `let vector = vector[1.0, 2.0]`
	// builds a literal and then names it.
	p.bindValueName(name.Lexeme)
	return ast.LetStmt{Name: name.Lexeme, TypeHint: typeHint, Value: value}, nil
}

func (p *parser) parseVarStmt() (ast.Stmt, error) {
	p.advance()
	name, err := p.expectIdentifierLike("expected identifier after 'var'")
	if err != nil {
		return nil, err
	}
	var typeHint *ast.TypeRef
	if p.match(lex.Colon) {
		parsedType, typeErr := p.parseTypeRef()
		if typeErr != nil {
			return nil, typeErr
		}
		typeHint = &parsedType
	}
	if _, err := p.expect(lex.Assign, "expected '=' after binding name"); err != nil {
		return nil, err
	}
	value, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	p.bindValueName(name.Lexeme)
	return ast.VarStmt{Name: name.Lexeme, TypeHint: typeHint, Value: value}, nil
}

func (p *parser) parseAssignStmt() (ast.Stmt, error) {
	name, err := p.expectIdentifierLike("expected assignment target")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.Assign, "expected '=' after assignment target"); err != nil {
		return nil, err
	}
	value, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	return ast.AssignStmt{Name: name.Lexeme, Value: value}, nil
}

func (p *parser) tryParseIdentifierLeadingAssignment() (ast.Stmt, bool, error) {
	savedPosition := p.position
	name, err := p.expectIdentifierLike("expected assignment target")
	if err != nil {
		return nil, false, err
	}

	if p.match(lex.Assign) {
		value, err := p.parseExpression()
		if err != nil {
			return nil, false, err
		}
		if p.match(lex.Comma) {
			return nil, false, p.errorAtCurrent("destructuring assignment requires exactly one right-hand expression")
		}
		return ast.AssignStmt{Name: name.Lexeme, Value: value}, true, nil
	}

	if p.match(lex.Comma) {
		return nil, false, p.errorAtCurrent("destructuring assignment is not supported; use a record return value")
	}

	if p.match(lex.Dot) {
		field, err := p.expectIdentifierLike("expected field name after '.'")
		if err != nil {
			return nil, false, err
		}
		if p.match(lex.LeftBracket) {
			indices, err := p.parseAssignmentIndexChain()
			if err != nil {
				return nil, false, err
			}
			if !p.match(lex.Assign) {
				p.position = savedPosition
				return nil, false, nil
			}
			value, err := p.parseExpression()
			if err != nil {
				return nil, false, err
			}
			return ast.FieldIndexAssignStmt{Target: name.Lexeme, Field: field.Lexeme, Indices: indices, Value: value}, true, nil
		}
		if !p.match(lex.Assign) {
			p.position = savedPosition
			return nil, false, nil
		}
		value, err := p.parseExpression()
		if err != nil {
			return nil, false, err
		}
		return ast.FieldAssignStmt{Target: name.Lexeme, Field: field.Lexeme, Value: value}, true, nil
	}

	if !p.match(lex.LeftBracket) {
		p.position = savedPosition
		return nil, false, nil
	}

	indices, err := p.parseAssignmentIndexChain()
	if err != nil {
		return nil, false, err
	}
	if !p.match(lex.Assign) {
		p.position = savedPosition
		return nil, false, nil
	}

	value, err := p.parseExpression()
	if err != nil {
		return nil, false, err
	}
	return ast.IndexAssignStmt{Target: name.Lexeme, Indices: indices, Value: value}, true, nil
}

func (p *parser) parseAssignmentIndexChain() ([]ast.Expr, error) {
	indices := make([]ast.Expr, 0, 2)
	index, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	indices = append(indices, index)
	for p.match(lex.Comma) {
		nextIndex, nextErr := p.parseExpression()
		if nextErr != nil {
			return nil, nextErr
		}
		indices = append(indices, nextIndex)
	}
	if _, err := p.expect(lex.RightBracket, "expected ']' after index assignment target"); err != nil {
		return nil, err
	}
	for p.match(lex.LeftBracket) {
		nestedIndex, nestedErr := p.parseExpression()
		if nestedErr != nil {
			return nil, nestedErr
		}
		indices = append(indices, nestedIndex)
		if _, err := p.expect(lex.RightBracket, "expected ']' after nested index assignment target"); err != nil {
			return nil, err
		}
	}
	return indices, nil
}

func (p *parser) parseReturnStmt() (ast.Stmt, error) {
	p.advance()
	if !p.isExpressionStart(p.current().Kind) {
		return ast.ReturnStmt{}, nil
	}
	value, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	return ast.ReturnStmt{Value: value}, nil
}

func (p *parser) parseExprStmt() (ast.Stmt, error) {
	value, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	return ast.ExprStmt{Value: value}, nil
}

func (p *parser) parseForStmt() (ast.Stmt, error) {
	p.advance()
	name, err := p.expectIdentifierLike("expected loop variable after 'for'")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.KeywordIn, "expected 'in' after loop variable"); err != nil {
		return nil, err
	}
	rangeExpr, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	direction := ast.ForDirectionAsc
	var descendStep ast.Expr
	if p.match(lex.KeywordDescend) {
		direction = ast.ForDirectionDesc
		if p.current().Kind != lex.LeftBrace {
			descendStep, err = p.parseBinaryExpr(precedenceOr)
			if err != nil {
				return nil, err
			}
		}
	}
	// The loop variable is in scope for the body, not for its own range.
	loopScope := p.enterNameScope()
	p.bindValueName(name.Lexeme)
	body, err := p.parseBlock()
	p.leaveNameScope(loopScope)
	if err != nil {
		return nil, err
	}
	return ast.ForStmt{Name: name.Lexeme, Range: rangeExpr, Direction: direction, DescendStep: descendStep, Body: body}, nil
}

func (p *parser) parseMatchStmt() (ast.Stmt, error) {
	p.advance()
	subject, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.LeftBrace, "expected '{' to start match"); err != nil {
		return nil, err
	}

	okName, okBody, err := p.parseMatchArm("ok")
	if err != nil {
		return nil, err
	}
	errName, errBody, err := p.parseMatchArm("err")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.RightBrace, "expected '}' to close match"); err != nil {
		return nil, err
	}

	return ast.MatchStmt{Subject: subject, OkName: okName, OkBody: okBody, ErrName: errName, ErrBody: errBody}, nil
}

func (p *parser) parseIfStmt() (ast.Stmt, error) {
	p.advance()
	condition, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	thenBody, err := p.parseBlock()
	if err != nil {
		return nil, err
	}

	var elseBody *ast.Block
	if p.match(lex.KeywordElse) {
		block, err := p.parseBlock()
		if err != nil {
			return nil, err
		}
		elseBody = &block
	}

	return ast.IfStmt{Condition: condition, ThenBody: thenBody, ElseBody: elseBody}, nil
}

func (p *parser) parseWhileStmt() (ast.Stmt, error) {
	p.advance()
	condition, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	return ast.WhileStmt{Condition: condition, Body: body}, nil
}

func (p *parser) isExpressionStart(kind lex.TokenKind) bool {
	switch kind {
	case lex.IntLiteral, lex.FloatLiteral, lex.KeywordTrue, lex.KeywordFalse, lex.StringLiteral, lex.Identifier, lex.KeywordFn, lex.KeywordFlow, lex.KeywordState, lex.KeywordStep, lex.LeftParen, lex.LeftBracket, lex.LeftAngle, lex.KeywordSwitch, lex.KeywordIf, lex.KeywordBatch, lex.KeywordWhen, lex.KeywordMatch, lex.KeywordNot, lex.KeywordAwait, lex.Minus, lex.DotDot:
		return true
	default:
		return false
	}
}

func (p *parser) parseMatchArm(expectedName string) (string, ast.Block, error) {
	name, err := p.expect(lex.Identifier, fmt.Sprintf("expected '%s' arm", expectedName))
	if err != nil {
		return "", ast.Block{}, err
	}
	if name.Lexeme != expectedName {
		return "", ast.Block{}, p.errorAtToken(name, fmt.Sprintf("expected '%s' arm", expectedName))
	}
	if _, err := p.expect(lex.LeftParen, fmt.Sprintf("expected '(' after '%s'", expectedName)); err != nil {
		return "", ast.Block{}, err
	}
	binding, err := p.expectIdentifierLike(fmt.Sprintf("expected identifier in %s arm", expectedName))
	if err != nil {
		return "", ast.Block{}, err
	}
	if _, err := p.expect(lex.RightParen, fmt.Sprintf("expected ')' after %s binding", expectedName)); err != nil {
		return "", ast.Block{}, err
	}
	if _, err := p.expect(lex.Arrow, fmt.Sprintf("expected arrow after %s arm", expectedName)); err != nil {
		return "", ast.Block{}, err
	}
	armScope := p.enterNameScope()
	p.bindValueName(binding.Lexeme)
	body, err := p.parseBlock()
	p.leaveNameScope(armScope)
	if err != nil {
		return "", ast.Block{}, err
	}
	return binding.Lexeme, body, nil
}

func (p *parser) parseExpression() (ast.Expr, error) {
	// An expression nested in the count of a matrix row, in parentheses or
	// as an argument, is an ordinary expression again.
	outer := p.matrixRowCountOpen
	p.matrixRowCountOpen = false
	defer func() { p.matrixRowCountOpen = outer }()
	return p.parseRangeExpr()
}

// parseMatrixRowCount parses the count of `[row] ... count`. The rows of a
// matrix literal are written one after another with nothing between them, so
// a `[` that follows the count starts the next row. A count that indexes
// something is written in parentheses: `[0.0, 0.0] ... (counts[i])`.
func (p *parser) parseMatrixRowCount() (ast.Expr, error) {
	outer := p.matrixRowCountOpen
	p.matrixRowCountOpen = true
	defer func() { p.matrixRowCountOpen = outer }()
	return p.parseBinaryExpr(precedenceOr)
}

func (p *parser) parseRangeExpr() (ast.Expr, error) {
	if p.match(lex.DotDot) {
		var end ast.Expr
		var err error
		if p.current().Kind == lex.KeywordStep && p.isExpressionStart(p.peek(1).Kind) && p.peek(1).Kind != lex.LeftParen {
			return nil, p.errorAtCurrent("open-ended stepped ranges are not supported in M0")
		}
		if p.isExpressionStart(p.current().Kind) {
			end, err = p.parseBinaryExpr(precedenceOr)
			if err != nil {
				return nil, err
			}
		}
		if p.current().Kind == lex.KeywordStep {
			return nil, p.errorAtCurrent("open-ended stepped ranges are not supported in M0")
		}
		return ast.RangeExpr{End: end}, nil
	}

	start, err := p.parseBinaryExpr(precedenceOr)
	if err != nil {
		return nil, err
	}
	if !p.match(lex.DotDot) {
		return start, nil
	}

	var end ast.Expr
	if p.current().Kind == lex.KeywordStep && p.isExpressionStart(p.peek(1).Kind) && p.peek(1).Kind != lex.LeftParen {
		return nil, p.errorAtCurrent("open-ended stepped ranges are not supported in M0")
	}
	if p.isExpressionStart(p.current().Kind) {
		end, err = p.parseBinaryExpr(precedenceOr)
		if err != nil {
			return nil, err
		}
	}

	var step ast.Expr
	if p.match(lex.KeywordStep) {
		if end == nil {
			return nil, p.errorAtCurrent("open-ended stepped ranges are not supported in M0")
		}
		step, err = p.parseBinaryExpr(precedenceOr)
		if err != nil {
			return nil, err
		}
	}

	return ast.RangeExpr{Start: start, End: end, Step: step}, nil
}

func (p *parser) parseBinaryExpr(minPrecedence int) (ast.Expr, error) {
	return syntax.ParseBinary(minPrecedence, p.parsePrefixExpr, func() (string, int, bool) {
		t := p.current()
		precedence, ok := binaryPrecedence(t.Kind)
		return t.Lexeme, precedence, ok
	}, p.advance, func(left ast.Expr, op string, right ast.Expr) ast.Expr {
		return ast.BinaryExpr{Left: left, Operator: op, Right: right}
	})
}

func (p *parser) parsePrefixExpr() (ast.Expr, error) {
	if p.current().Kind == lex.Bang {
		return nil, p.errorAtCurrent("'!' is not boolean not in Oct; use 'not' (postfix 'expr!' remains valid unwrap syntax)")
	}
	if p.match(lex.Minus) {
		operand, err := p.parsePrefixExpr()
		if err != nil {
			return nil, err
		}
		return ast.UnaryExpr{Operator: "-", Operand: operand}, nil
	}
	if p.match(lex.KeywordNot) {
		operand, err := p.parseBinaryExpr(precedenceComparison)
		if err != nil {
			return nil, err
		}
		return ast.UnaryExpr{Operator: "not", Operand: operand}, nil
	}
	if p.current().Kind == lex.KeywordAwait {
		token := p.current()
		p.advance()
		operand, err := p.parsePrefixExpr()
		if err != nil {
			return nil, err
		}
		return ast.AwaitExpr{Inner: operand, Line: token.Line, Column: token.Column}, nil
	}
	return p.parsePostfixExpr()
}

// inferredCallType is the type-argument slot of a call to a builtin that
// takes its type from the value it is given, such as `Json.Text(value)`, and
// nil for any other callee. The typechecker fills the slot in; see
// ast.CallType.
func inferredCallType(callee ast.Expr) []ast.TypeRef {
	access, ok := callee.(ast.FieldAccessExpr)
	if !ok {
		return nil
	}
	namespace, ok := access.Target.(ast.IdentifierExpr)
	if !ok {
		return nil
	}
	if json, ok := builtin.LookupJson(namespace.Name + "." + access.Field); ok && json.Writes() {
		return []ast.TypeRef{{Inferred: true}}
	}
	return nil
}

func (p *parser) parsePostfixExpr() (ast.Expr, error) {
	expr, err := p.parsePrimaryExpr()
	if err != nil {
		return nil, err
	}

	for {
		switch {
		case p.current().Kind == lex.LeftParen:
			callToken := p.current()
			arguments, err := p.parseCallArguments()
			if err != nil {
				return nil, err
			}
			expr = ast.CallExpr{Callee: expr, TypeArguments: inferredCallType(expr), Arguments: arguments, Line: callToken.Line, Column: callToken.Column}
		case isOptionName(expr) && !p.literalNameIsBound(ast.OptionTypeName) && (p.current().Kind == lex.Dot || (p.current().Kind == lex.LeftAngle && p.looksLikeOptionVariant())):
			// `Option.Variant`, `Option<T>.Variant`, and either with a
			// payload. See ast.AsOptionConstruction for the node.
			callToken := p.current()
			typeArguments := []ast.TypeRef{{Inferred: true}}
			if p.current().Kind == lex.LeftAngle {
				var err error
				typeArguments, err = p.parseTypeArguments()
				if err != nil {
					return nil, err
				}
				if len(typeArguments) != 1 {
					return nil, p.errorAtToken(callToken, fmt.Sprintf("Option takes one type argument, got %d", len(typeArguments)))
				}
			}
			if _, err := p.expect(lex.Dot, "expected '.' after Option<T>"); err != nil {
				return nil, err
			}
			variant, err := p.expectIdentifierLike("expected `None` or `Some` after `Option.`")
			if err != nil {
				return nil, err
			}
			var arguments []ast.Expr
			if p.current().Kind == lex.LeftParen {
				if variant.Lexeme == ast.OptionNoneVariant {
					return nil, p.errorAtCurrent("`Option.None` takes no payload; write it without parentheses")
				}
				arguments, err = p.parseCallArguments()
				if err != nil {
					return nil, err
				}
			}
			expr = ast.CallExpr{
				Callee:        ast.FieldAccessExpr{Target: expr, Field: variant.Lexeme},
				TypeArguments: typeArguments,
				Arguments:     arguments,
				Line:          callToken.Line,
				Column:        callToken.Column,
			}
		case p.current().Kind == lex.LeftAngle && p.looksLikeGenericRecordLiteral():
			typeArguments, err := p.parseTypeArguments()
			if err != nil {
				return nil, err
			}
			typeName, err := p.flattenTypeExpr(expr)
			if err != nil {
				return nil, err
			}
			fields, err := p.parseRecordLiteralFields("record literal", false)
			if err != nil {
				return nil, err
			}
			expr = ast.RecordLiteralExpr{TypeName: typeName, TypeArguments: typeArguments, Fields: fields}
		case p.current().Kind == lex.LeftAngle && p.looksLikeTypeArgumentList():
			callToken := p.current()
			typeArguments, err := p.parseTypeArguments()
			if err != nil {
				return nil, err
			}
			arguments, err := p.parseCallArguments()
			if err != nil {
				return nil, err
			}
			expr = ast.CallExpr{Callee: expr, TypeArguments: typeArguments, Arguments: arguments, Line: callToken.Line, Column: callToken.Column}
		case p.matrixRowCountOpen && p.current().Kind == lex.LeftBracket:
			// The next row of the matrix literal; see parseMatrixRowCount.
			return expr, nil
		case p.packageLetOpen && p.current().Kind == lex.LeftBracket && p.current().Line > p.peek(-1).Line:
			return expr, nil
		case p.current().Kind == lex.LeftBracket && p.looksLikeLegacyTypeArgumentList():
			return nil, p.errorAtCurrent("type arguments must use '<...>'; legacy '[...]' syntax is no longer supported")
		case p.current().Kind == lex.LeftBrace && p.looksLikeRecordLiteral() && p.isRecordLiteralTypeExpr(expr):
			typeName, err := p.flattenTypeExpr(expr)
			if err != nil {
				return nil, err
			}
			expr, err = p.parseRecordLiteralExpr(typeName)
			if err != nil {
				return nil, err
			}
		case p.match(lex.KeywordWith):
			fields, err := p.parseRecordLiteralFields("record update", true)
			if err != nil {
				return nil, err
			}
			expr = ast.RecordUpdateExpr{Source: expr, Fields: fields}
		case p.match(lex.Dot):
			field, err := p.expectIdentifierLike("expected field name after '.'")
			if err != nil {
				return nil, err
			}
			expr = ast.FieldAccessExpr{Target: expr, Field: field.Lexeme}
		case p.match(lex.LeftBracket):
			var indices []ast.Expr
			for {
				index, err := p.parseExpression()
				if err != nil {
					return nil, err
				}
				indices = append(indices, index)
				if !p.match(lex.Comma) {
					break
				}
			}
			if _, err := p.expect(lex.RightBracket, "expected ']' after index expression"); err != nil {
				return nil, err
			}
			expr = ast.IndexExpr{Target: expr, Indices: indices}
		case p.match(lex.Question):
			expr = ast.PropagateExpr{Inner: expr}
		case p.match(lex.Bang):
			expr = ast.UnwrapExpr{Inner: expr}
		default:
			return expr, nil
		}
	}
}

func (p *parser) looksLikeTypeArgumentList() bool {
	start := p.position
	p.advance()
	if p.current().Kind == lex.RightAngle {
		p.position = start
		return false
	}
	for {
		if _, err := p.parseTypeRef(); err != nil {
			p.position = start
			return false
		}
		if !p.match(lex.Comma) {
			break
		}
	}
	if p.current().Kind != lex.RightAngle {
		p.position = start
		return false
	}
	p.advance()
	isTypeArgCall := p.current().Kind == lex.LeftParen
	p.position = start
	return isTypeArgCall
}

func isOptionName(expr ast.Expr) bool {
	identifier, ok := expr.(ast.IdentifierExpr)
	return ok && identifier.Name == ast.OptionTypeName
}

// looksLikeOptionVariant reports whether the `<` after `Option` opens a type
// argument that a variant follows, as in `Option<Float>.None`.
func (p *parser) looksLikeOptionVariant() bool {
	start := p.position
	defer func() { p.position = start }()
	p.advance()
	for {
		if _, err := p.parseTypeRef(); err != nil {
			return false
		}
		if !p.match(lex.Comma) {
			break
		}
	}
	if p.current().Kind != lex.RightAngle {
		return false
	}
	p.advance()
	return p.current().Kind == lex.Dot
}

func (p *parser) looksLikeGenericRecordLiteral() bool {
	start := p.position
	p.advance()
	for {
		if _, err := p.parseTypeRef(); err != nil {
			p.position = start
			return false
		}
		if !p.match(lex.Comma) {
			break
		}
	}
	if p.current().Kind != lex.RightAngle {
		p.position = start
		return false
	}
	p.advance()
	isRecord := p.current().Kind == lex.LeftBrace && p.looksLikeRecordLiteral()
	p.position = start
	return isRecord
}

func (p *parser) looksLikeLegacyTypeArgumentList() bool {
	start := p.position
	p.advance()
	if p.current().Kind == lex.RightBracket {
		p.position = start
		return false
	}
	if _, err := p.parseTypeRef(); err != nil {
		p.position = start
		return false
	}
	if p.current().Kind != lex.RightBracket {
		p.position = start
		return false
	}
	p.advance()
	isTypeArgCall := p.current().Kind == lex.LeftParen
	p.position = start
	return isTypeArgCall
}

func (p *parser) parseTypeArguments() ([]ast.TypeRef, error) {
	if _, err := p.expect(lex.LeftAngle, "expected '<' before type arguments"); err != nil {
		return nil, err
	}
	typeArguments := make([]ast.TypeRef, 0, 2)
	for {
		typeArgument, err := p.parseTypeRef()
		if err != nil {
			return nil, err
		}
		typeArguments = append(typeArguments, typeArgument)
		if !p.match(lex.Comma) {
			break
		}
	}
	if _, err := p.expectTypeClose("expected '>' after type arguments"); err != nil {
		return nil, err
	}
	return typeArguments, nil
}

func (p *parser) isRecordLiteralTypeExpr(expr ast.Expr) bool {
	switch node := expr.(type) {
	case ast.IdentifierExpr:
		return true
	case ast.FieldAccessExpr:
		_, ok := node.Target.(ast.IdentifierExpr)
		return ok
	default:
		return false
	}
}

func (p *parser) flattenTypeExpr(expr ast.Expr) (string, error) {
	switch node := expr.(type) {
	case ast.IdentifierExpr:
		return node.Name, nil
	case ast.FieldAccessExpr:
		left, ok := node.Target.(ast.IdentifierExpr)
		if !ok {
			return "", p.errorAtCurrent("qualified symbol form is not supported here")
		}
		return left.Name + "." + node.Field, nil
	default:
		return "", p.errorAtCurrent("qualified symbol form is not supported here")
	}
}

func (p *parser) parseCallArguments() ([]ast.Expr, error) {
	if _, err := p.expect(lex.LeftParen, "expected '(' after function name"); err != nil {
		return nil, err
	}
	if p.current().Kind == lex.RightParen {
		p.advance()
		return nil, nil
	}

	var arguments []ast.Expr
	for {
		argument, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		arguments = append(arguments, argument)
		if !p.match(lex.Comma) {
			break
		}
	}
	if _, err := p.expect(lex.RightParen, "expected ')' after argument list"); err != nil {
		return nil, err
	}
	return arguments, nil
}

func (p *parser) parsePrimaryExpr() (ast.Expr, error) {
	if p.current().Kind == lex.KeywordFn {
		return p.parseFunctionExpr()
	}
	token := p.current()
	switch token.Kind {
	case lex.LeftAngle:
		if p.peek(1).Kind != lex.Identifier {
			return nil, p.errorAtCurrent("expected markup tag name after '<'")
		}
		return p.parseMarkupElement()
	case lex.Dot:
		p.advance()
		field, err := p.expectIdentifierLike("expected selector field name after '.'")
		if err != nil {
			return nil, err
		}
		return ast.SelectorExpr{Field: field.Lexeme, Line: token.Line, Column: token.Column}, nil
	case lex.KeywordSwitch:
		return p.parseSwitchExpr()
	case lex.KeywordIf:
		return p.parseIfExpr()
	case lex.KeywordBatch:
		return p.parseBatchExpr()
	case lex.KeywordWhen:
		return p.parseUtilityWhenExpr()
	case lex.KeywordMatch:
		return p.parseMatchExpr()
	case lex.IntLiteral:
		p.advance()
		if p.current().Kind == lex.Identifier && p.current().Lexeme == "C" && tokensAdjacent(token, p.current()) && !literalSuffixContinuesAsDimensionSpec(p.peek(1)) {
			p.advance()
			intValue, err := strconv.ParseInt(token.Lexeme, 10, 64)
			if err != nil {
				return nil, p.errorAtToken(token, "invalid integer literal")
			}
			kelvin := float64(intValue) + 273.15
			kelvinDim, _ := dimension.FromBaseName("K")
			return ast.FloatLiteral{Value: strconv.FormatFloat(kelvin, 'g', -1, 64), Dimension: kelvinDim, HasUnit: true}, nil
		}
		if p.current().Kind == lex.Identifier && p.current().Lexeme == "deg" && tokensAdjacent(token, p.current()) {
			p.advance()
			intValue, err := strconv.ParseInt(token.Lexeme, 10, 64)
			if err != nil {
				return nil, p.errorAtToken(token, "invalid integer literal")
			}
			radians := float64(intValue) * math.Pi / 180.0
			return ast.FloatLiteral{Value: strconv.FormatFloat(radians, 'g', -1, 64), Dimension: dimension.Zero(), HasUnit: false}, nil
		}
		dim, hasUnit, err := p.parseLiteralUnitSuffix(token)
		if err != nil {
			return nil, err
		}
		return ast.IntegerLiteral{Value: token.Lexeme, Dimension: dim, HasUnit: hasUnit}, nil
	case lex.FloatLiteral:
		p.advance()
		if p.current().Kind == lex.Identifier && p.current().Lexeme == "C" && tokensAdjacent(token, p.current()) && !literalSuffixContinuesAsDimensionSpec(p.peek(1)) {
			p.advance()
			floatValue, err := strconv.ParseFloat(token.Lexeme, 64)
			if err != nil {
				return nil, p.errorAtToken(token, "invalid float literal")
			}
			kelvin := floatValue + 273.15
			kelvinDim, _ := dimension.FromBaseName("K")
			return ast.FloatLiteral{Value: strconv.FormatFloat(kelvin, 'g', -1, 64), Dimension: kelvinDim, HasUnit: true}, nil
		}
		if p.current().Kind == lex.Identifier && p.current().Lexeme == "deg" && tokensAdjacent(token, p.current()) {
			p.advance()
			floatValue, err := strconv.ParseFloat(token.Lexeme, 64)
			if err != nil {
				return nil, p.errorAtToken(token, "invalid float literal")
			}
			radians := floatValue * math.Pi / 180.0
			return ast.FloatLiteral{Value: strconv.FormatFloat(radians, 'g', -1, 64), Dimension: dimension.Zero(), HasUnit: false}, nil
		}
		dim, hasUnit, err := p.parseLiteralUnitSuffix(token)
		if err != nil {
			return nil, err
		}
		return ast.FloatLiteral{Value: token.Lexeme, Dimension: dim, HasUnit: hasUnit}, nil
	case lex.StringLiteral:
		p.advance()
		return ast.StringLiteralExpr{Value: token.Lexeme}, nil
	case lex.KeywordTrue:
		p.advance()
		return ast.BoolLiteral{Value: true}, nil
	case lex.KeywordFalse:
		p.advance()
		return ast.BoolLiteral{Value: false}, nil
	case lex.Identifier, lex.KeywordFlow, lex.KeywordState, lex.KeywordStep, lex.KeywordDescend:
		p.advance()
		if token.Lexeme == "vector" && p.current().Kind == lex.LeftBracket && !p.literalNameIsBound("vector") {
			return p.parseVectorLiteralExpr()
		}
		// `matrix[[...]]` is the literal. `matrix[` followed by anything else
		// indexes a value named `matrix`; `matrix[]` stays on the literal path
		// so that it reports an empty literal.
		if token.Lexeme == "matrix" && p.current().Kind == lex.LeftBracket {
			if next := p.peek(1).Kind; next == lex.LeftBracket || next == lex.RightBracket {
				return p.parseMatrixLiteralExpr()
			}
		}
		return ast.IdentifierExpr{Name: token.Lexeme}, nil
	case lex.LeftParen:
		p.advance()
		inner, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(lex.RightParen, "expected ')' after expression"); err != nil {
			return nil, err
		}
		return ast.ParenExpr{Inner: inner}, nil
	case lex.LeftBracket:
		return p.parseArrayLiteralExpr()
	case lex.Ellipsis:
		return nil, p.errorAtCurrent(ellipsisMisplaced)
	default:
		return nil, p.errorAtCurrent("expected expression")
	}
}

// ellipsisMisplaced is the diagnostic for `...` anywhere but after an element
// of an array, vector or matrix-row literal. Readers who know `...` as a
// spread or as a range in another language land here.
const ellipsisMisplaced = "`...` repeats an element inside an array literal, as in `[0 ... n]`; it does not spread a collection and it is not a range (a range is `a..b`)"

func (p *parser) parseMarkupElement() (ast.Expr, error) {
	open := p.current()
	p.advance()
	tag, err := p.parseMarkupName("expected markup tag name")
	if err != nil {
		return nil, err
	}
	element := ast.MarkupElementExpr{Tag: tag, Line: open.Line, Column: open.Column}
	spansAtEntry := len(p.markupSpans)
	seen := map[string]struct{}{}
	for p.current().Kind != lex.RightAngle && !(p.current().Kind == lex.Slash && p.peek(1).Kind == lex.RightAngle) {
		name, nameErr := p.expectIdentifierLike("expected markup attribute name")
		if nameErr != nil {
			return nil, nameErr
		}
		key := strings.ToLower(name.Lexeme)
		if _, exists := seen[key]; exists {
			return nil, p.errorAtToken(name, fmt.Sprintf("duplicate attribute %s", name.Lexeme))
		}
		seen[key] = struct{}{}
		if _, err := p.expect(lex.Assign, "expected '=' after markup attribute name"); err != nil {
			return nil, err
		}
		var value ast.Expr
		if p.current().Kind == lex.StringLiteral {
			value = ast.StringLiteralExpr{Value: p.current().Lexeme}
			p.advance()
		} else if p.match(lex.LeftBrace) {
			value, err = p.parseExpression()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(lex.RightBrace, "expected '}' after markup attribute expression"); err != nil {
				return nil, err
			}
		} else {
			return nil, p.errorAtCurrent("markup attribute value must be a string literal or '{ expression }'")
		}
		element.Attributes = append(element.Attributes, ast.MarkupAttribute{Name: name.Lexeme, Value: value, Line: name.Line, Column: name.Column})
	}
	if p.current().Kind == lex.Slash {
		slash := p.current()
		p.advance()
		end, err := p.expect(lex.RightAngle, "expected '>' after '/' in self-closing markup tag")
		if err != nil {
			return nil, err
		}
		p.markupSpans = append(p.markupSpans, ast.MarkupSpan{Offset: open.Offset, EndOffset: end.EndOffset, BodyOffset: end.EndOffset, TerminatorOffset: slash.Offset})
		return element, nil
	}
	endOpen, err := p.expect(lex.RightAngle, "expected '>' after markup tag")
	if err != nil {
		return nil, err
	}
	bodyStart := endOpen.EndOffset
	structuredStart := p.position
	children, closeStart, parseErr := p.parseMarkupChildren(tag, bodyStart)
	if parseErr == nil {
		element.Children = children
		element.RawBody = p.sourceText[bodyStart:closeStart]
		p.markupSpans = append(p.markupSpans, ast.MarkupSpan{Offset: open.Offset, EndOffset: p.tokens[p.position-1].EndOffset, BodyOffset: bodyStart, TerminatorOffset: closeStart})
		return element, nil
	}

	// A raw-body target is resolved only after all package declarations are
	// known. Preserve the exact candidate here and defer the structured parse
	// error; ordinary targets surface it during markup elaboration.
	p.position = structuredStart
	needle := "</" + tag + ">"
	rel := strings.Index(p.sourceText[bodyStart:], needle)
	if rel < 0 {
		return nil, parseErr
	}
	closeStart = bodyStart + rel
	closeEnd := closeStart + len(needle)
	for p.current().Kind != lex.EOF && p.current().EndOffset <= closeEnd {
		p.advance()
	}
	element.RawBody = p.sourceText[bodyStart:closeStart]
	element.StructuredError = parseErr.Error()
	// The failed structured parse may have recorded nested elements that the
	// raw reading does not have.
	p.markupSpans = append(p.markupSpans[:spansAtEntry], ast.MarkupSpan{Offset: open.Offset, EndOffset: closeEnd, BodyOffset: bodyStart, TerminatorOffset: closeStart})
	return element, nil
}

func (p *parser) parseMarkupName(message string) (string, error) {
	first, err := p.expect(lex.Identifier, message)
	if err != nil {
		return "", err
	}
	name := first.Lexeme
	if p.match(lex.Dot) {
		second, err := p.expectIdentifierLike("expected qualified markup tag name after '.'")
		if err != nil {
			return "", err
		}
		name += "." + second.Lexeme
	}
	return name, nil
}

func (p *parser) parseMarkupChildren(tag string, cursor int) ([]ast.MarkupChild, int, error) {
	var children []ast.MarkupChild
	for {
		if p.current().Kind == lex.EOF {
			return nil, 0, p.errorAtCurrent(fmt.Sprintf("missing closing tag </%s>", tag))
		}
		special := p.position
		for p.peek(special-p.position).Kind != lex.EOF {
			t := p.peek(special - p.position)
			n := p.peek(special - p.position + 1)
			if t.Kind == lex.LeftBrace || (t.Kind == lex.LeftAngle && (n.Kind == lex.Identifier || n.Kind == lex.Slash)) {
				break
			}
			special++
		}
		textEnd := p.tokens[special].Offset
		if textEnd > cursor {
			children = append(children, ast.MarkupChild{Text: p.sourceText[cursor:textEnd]})
		}
		p.position = special
		if p.current().Kind == lex.LeftBrace {
			brace := p.current()
			p.advance()
			value, err := p.parseExpression()
			if err != nil {
				return nil, 0, err
			}
			end, err := p.expect(lex.RightBrace, "expected '}' after embedded markup expression")
			if err != nil {
				return nil, 0, err
			}
			children = append(children, ast.MarkupChild{Value: value, Line: brace.Line, Column: brace.Column})
			cursor = end.EndOffset
			continue
		}
		if p.peek(1).Kind == lex.Slash {
			closeStart := p.current().Offset
			p.advance()
			p.advance()
			closing, err := p.parseMarkupName("expected closing markup tag name")
			if err != nil {
				return nil, 0, err
			}
			if closing != tag {
				return nil, 0, p.errorAtCurrent(fmt.Sprintf("mismatched closing tag: expected </%s>, got </%s>", tag, closing))
			}
			if _, err := p.expect(lex.RightAngle, "expected '>' after closing markup tag"); err != nil {
				return nil, 0, err
			}
			return children, closeStart, nil
		}
		value, err := p.parseMarkupElement()
		if err != nil {
			return nil, 0, err
		}
		children = append(children, ast.MarkupChild{Value: value})
		cursor = p.tokens[p.position-1].EndOffset
	}
}

func (p *parser) parseFunctionExpr() (ast.Expr, error) {
	// A function value sees its parameters and its captures, and nothing of
	// the function around it. Capture values are read in the outer scope.
	outerBindings := p.literalNameBindings
	p.literalNameBindings = nil
	defer func() { p.literalNameBindings = outerBindings }()
	fnToken, err := p.expect(lex.KeywordFn, "expected 'fn'")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.LeftParen, "expected '(' after 'fn'"); err != nil {
		return nil, err
	}
	parameters, err := p.parseParameters()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.RightParen, "expected ')' after parameter list"); err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.Arrow, "expected arrow before anonymous function return type"); err != nil {
		return nil, err
	}
	returnType, err := p.parseTypeRef()
	if err != nil {
		return nil, err
	}
	function := ast.FunctionExpr{Parameters: parameters, ReturnType: returnType, Line: fnToken.Line, Column: fnToken.Column}
	if p.match(lex.Bang) {
		errorType, err := p.parseTypeRef()
		if err != nil {
			return nil, err
		}
		function.IsFallible = true
		function.ErrorType = &errorType
	}
	if p.match(lex.KeywordWith) {
		if _, err := p.expect(lex.LeftBrace, "expected '{' after anonymous function 'with'"); err != nil {
			return nil, err
		}
		for p.current().Kind != lex.RightBrace {
			if p.current().Kind == lex.EOF {
				return nil, p.errorAtCurrent("expected '}' to close capture environment")
			}
			name, err := p.expectIdentifierLike("expected capture name")
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(lex.Colon, "expected ':' after capture name"); err != nil {
				return nil, err
			}
			innerBindings := p.literalNameBindings
			p.literalNameBindings = outerBindings
			value, err := p.parseExpression()
			p.literalNameBindings = innerBindings
			if err != nil {
				return nil, err
			}
			p.bindValueName(name.Lexeme)
			function.Captures = append(function.Captures, ast.CaptureBinding{Name: name.Lexeme, Value: value, Line: name.Line, Column: name.Column})
			p.match(lex.Comma)
		}
		p.advance()
	}
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	function.Body = body
	return function, nil
}

func (p *parser) parseBatchExpr() (ast.Expr, error) {
	p.advance()
	input, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.KeywordAs, "expected 'as' after batch input expression"); err != nil {
		return nil, err
	}
	itemName, err := p.expectIdentifierLike("expected item binding name after 'as'")
	if err != nil {
		return nil, err
	}
	itemScope := p.enterNameScope()
	p.bindValueName(itemName.Lexeme)
	body, err := p.parseBlock()
	p.leaveNameScope(itemScope)
	if err != nil {
		return nil, err
	}
	return ast.BatchExpr{Input: input, ItemName: itemName.Lexeme, Body: body}, nil
}

func (p *parser) parseUtilityWhenExpr() (ast.Expr, error) {
	p.advance()
	modeToken, err := p.expect(lex.Identifier, "expected 'policy' or 'utility' after 'when'")
	if err != nil {
		return nil, err
	}
	var (
		enumTarget      *ast.TypeRef
		policy          ast.UtilityWhenPolicy
		controllerBound bool
	)
	switch modeToken.Lexeme {
	case "policy":
		controllerBound = true
		policy, err = p.parseUtilityWhenPolicy()
		if err != nil {
			return nil, err
		}
	case "utility":
		controllerBound = false
		if p.current().Kind == lex.Identifier {
			target, err := p.parseTypeRef()
			if err != nil {
				return nil, err
			}
			enumTarget = &target
		}
		policy, err = p.parseStandaloneUtilityWhenPolicy()
		if err != nil {
			return nil, err
		}
	default:
		return nil, p.errorAtToken(modeToken, "expected 'policy' or 'utility' after 'when'")
	}
	if _, err := p.expect(lex.LeftBrace, "expected '{' to start utility when cases"); err != nil {
		return nil, err
	}

	cases := make([]ast.UtilityWhenCase, 0)
	var elseValue ast.Expr
	hasElse := false
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return nil, p.errorAtCurrent("expected '}' to close utility when")
		}
		switch p.current().Kind {
		case lex.KeywordCase:
			if hasElse {
				return nil, p.errorAtCurrent("case arms must come before else arm")
			}
			p.advance()
			value, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(lex.KeywordWhen, "expected 'when' after utility case value"); err != nil {
				return nil, err
			}
			condition, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			scoreToken, err := p.expect(lex.Identifier, "expected 'score' after utility case condition")
			if err != nil {
				return nil, err
			}
			if scoreToken.Lexeme != "score" {
				return nil, p.errorAtToken(scoreToken, "expected 'score' after utility case condition")
			}
			p.contextualExpressionStarts = append(p.contextualExpressionStarts, p.current().Offset)
			score, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			cases = append(cases, ast.UtilityWhenCase{Value: value, Condition: condition, Score: score})
		case lex.KeywordElse:
			if hasElse {
				return nil, p.errorAtCurrent("utility when can only have one else arm")
			}
			p.advance()
			value, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			elseValue = value
			hasElse = true
		default:
			return nil, p.errorAtCurrent("expected 'case' or 'else' in utility when")
		}
	}
	p.advance()
	siteID := p.nextUtilityWhenSiteID
	p.nextUtilityWhenSiteID++
	return ast.UtilityWhenExpr{
		SiteID:          siteID,
		EnumTarget:      enumTarget,
		Policy:          policy,
		Cases:           cases,
		Else:            elseValue,
		ControllerBound: controllerBound,
	}, nil
}

// parseStandaloneUtilityWhenPolicy supplies the policy of a `when utility`.
// A standalone utility `when` is a one-shot choice that keeps no commitment
// between evaluations, so hysteresis and min_commit could not do anything
// there. A policy block is rejected instead of being accepted and ignored.
func (p *parser) parseStandaloneUtilityWhenPolicy() (ast.UtilityWhenPolicy, error) {
	if p.current().Kind == lex.LeftBrace && p.position+1 < len(p.tokens) && p.tokens[p.position+1].Kind == lex.Identifier {
		return ast.UtilityWhenPolicy{}, p.errorAtToken(p.tokens[p.position+1], "`when utility` keeps no commitment between evaluations, so it takes no policy fields; `hysteresis` and `min_commit` belong to `when policy` inside a flow state")
	}
	return ast.UtilityWhenPolicy{
		Hysteresis: ast.IntegerLiteral{Value: "0"},
		MinCommit:  ast.IntegerLiteral{Value: "0"},
	}, nil
}

func (p *parser) parseUtilityWhenPolicy() (ast.UtilityWhenPolicy, error) {
	if _, err := p.expect(lex.LeftBrace, "expected '{' to start utility when policy"); err != nil {
		return ast.UtilityWhenPolicy{}, err
	}
	var (
		hysteresis ast.Expr
		minCommit  ast.Expr
	)
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return ast.UtilityWhenPolicy{}, p.errorAtCurrent("expected '}' to close utility when policy")
		}
		field, err := p.expect(lex.Identifier, "expected utility policy field name")
		if err != nil {
			return ast.UtilityWhenPolicy{}, err
		}
		if _, err := p.expect(lex.Colon, "expected ':' after utility policy field name"); err != nil {
			return ast.UtilityWhenPolicy{}, err
		}
		value, err := p.parseExpression()
		if err != nil {
			return ast.UtilityWhenPolicy{}, err
		}
		switch field.Lexeme {
		case "hysteresis":
			if hysteresis != nil {
				return ast.UtilityWhenPolicy{}, p.errorAtToken(field, "duplicate utility policy field 'hysteresis'")
			}
			hysteresis = value
		case "min_commit":
			if minCommit != nil {
				return ast.UtilityWhenPolicy{}, p.errorAtToken(field, "duplicate utility policy field 'min_commit'")
			}
			minCommit = value
		default:
			return ast.UtilityWhenPolicy{}, p.errorAtToken(field, fmt.Sprintf("unsupported utility policy field '%s'", field.Lexeme))
		}
	}
	p.advance()
	if hysteresis == nil {
		return ast.UtilityWhenPolicy{}, p.errorAtCurrent("utility policy requires 'hysteresis'")
	}
	if minCommit == nil {
		return ast.UtilityWhenPolicy{}, p.errorAtCurrent("utility policy requires 'min_commit'")
	}
	return ast.UtilityWhenPolicy{Hysteresis: hysteresis, MinCommit: minCommit}, nil
}

func (p *parser) parseIfExpr() (ast.Expr, error) {
	p.advance()
	condition, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	thenExpr, err := p.parseIfExprBranch("then")
	if err != nil {
		return nil, err
	}
	if !p.match(lex.KeywordElse) {
		return nil, p.errorAtCurrent("if expression requires else branch")
	}
	elseExpr, err := p.parseIfExprBranch("else")
	if err != nil {
		return nil, err
	}
	return ast.IfExpr{Condition: condition, ThenExpr: thenExpr, ElseExpr: elseExpr}, nil
}

func (p *parser) parseIfExprBranch(name string) (ast.Expr, error) {
	if name == "else" && p.current().Kind == lex.KeywordIf {
		return nil, p.errorAtCurrent("Oct does not support `else if`; use a switch expression for multi-way branching, or put a nested `if` inside the `else { ... }` block.")
	}
	if _, err := p.expect(lex.LeftBrace, fmt.Sprintf("expected '{' to start if expression %s branch", name)); err != nil {
		return nil, err
	}
	value, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.RightBrace, "expected '}' to close if expression branch"); err != nil {
		return nil, err
	}
	return value, nil
}

func (p *parser) looksLikeRecordLiteral() bool {
	if p.peek(0).Kind != lex.LeftBrace {
		return false
	}
	return p.isIdentifierLike(p.peek(1).Kind) && p.peek(2).Kind == lex.Colon
}

func (p *parser) parseRecordLiteralExpr(typeName string) (ast.Expr, error) {
	fields, err := p.parseRecordLiteralFields("record literal", false)
	if err != nil {
		return nil, err
	}
	return ast.RecordLiteralExpr{TypeName: typeName, Fields: fields}, nil
}

func (p *parser) parseRecordLiteralFields(context string, requireAtLeastOne bool) ([]ast.RecordLiteralField, error) {
	if _, err := p.expect(lex.LeftBrace, "expected '{' to start "+context); err != nil {
		return nil, err
	}

	var fields []ast.RecordLiteralField
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return nil, p.errorAtCurrent("expected '}' to close " + context)
		}
		name, err := p.expectIdentifierLike("expected " + context + " field name")
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(lex.Colon, "expected ':' after "+context+" field name"); err != nil {
			return nil, err
		}
		value, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		fields = append(fields, ast.RecordLiteralField{Name: name.Lexeme, Value: value})
	}
	p.advance()
	if requireAtLeastOne && len(fields) == 0 {
		return nil, p.errorAtCurrent(context + " requires at least one field")
	}
	return fields, nil
}

func (p *parser) parseSwitchExpr() (ast.Expr, error) {
	p.advance()
	var (
		subject           ast.Expr
		err               error
		isConditionSwitch bool
	)
	if p.current().Kind == lex.LeftBrace {
		isConditionSwitch = true
	} else {
		subject, err = p.parseExpression()
		if err != nil {
			return nil, err
		}
	}
	if _, err := p.expect(lex.LeftBrace, "expected '{' to start switch"); err != nil {
		return nil, err
	}

	var cases []ast.SwitchCase
	var elseValue ast.Expr
	hasElse := false
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return nil, p.errorAtCurrent("expected '}' to close switch")
		}
		switch p.current().Kind {
		case lex.KeywordCase:
			if hasElse {
				return nil, p.errorAtCurrent("case arms must come before else arm")
			}
			p.advance()
			var match ast.Expr
			if isConditionSwitch {
				match, err = p.parseExpression()
				if err != nil {
					return nil, err
				}
			} else {
				match, err = p.parseSwitchCaseLabel()
				if err != nil {
					return nil, err
				}
			}
			if _, err := p.expect(lex.Arrow, "expected arrow after case label"); err != nil {
				return nil, err
			}
			value, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			cases = append(cases, ast.SwitchCase{Match: match, Value: value})
		case lex.KeywordElse:
			if hasElse {
				return nil, p.errorAtCurrent("switch can only have one else arm")
			}
			p.advance()
			if _, err := p.expect(lex.Arrow, "expected arrow after else"); err != nil {
				return nil, err
			}
			value, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			elseValue = value
			hasElse = true
		default:
			return nil, p.errorAtCurrent("expected 'case' or 'else' in switch")
		}
	}
	p.advance()

	return ast.SwitchExpr{Subject: subject, Cases: cases, Else: elseValue}, nil
}

func (p *parser) parseSwitchCaseLabel() (ast.Expr, error) {
	token := p.current()
	switch token.Kind {
	case lex.IntLiteral, lex.FloatLiteral, lex.StringLiteral, lex.KeywordTrue, lex.KeywordFalse:
		return p.parsePrimaryExpr()
	case lex.Identifier:
		label := ast.Expr(ast.IdentifierExpr{Name: token.Lexeme})
		p.advance()
		for p.match(lex.Dot) {
			segment, err := p.expect(lex.Identifier, "expected identifier after '.' in case label")
			if err != nil {
				return nil, err
			}
			label = ast.FieldAccessExpr{Target: label, Field: segment.Lexeme}
		}
		if _, ok := label.(ast.FieldAccessExpr); !ok {
			return nil, p.errorAtCurrent("switch case enum label must be qualified as EnumName.Variant")
		}
		return label, nil
	default:
		return nil, p.errorAtCurrent("switch case must use int, float, bool, string literal, or qualified enum variant")
	}
}

func (p *parser) parseMatchExpr() (ast.Expr, error) {
	p.advance()
	subject, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(lex.LeftBrace, "expected '{' to start match"); err != nil {
		return nil, err
	}
	cases := make([]ast.MatchCase, 0)
	for p.current().Kind != lex.RightBrace {
		if p.current().Kind == lex.EOF {
			return nil, p.errorAtCurrent("expected '}' to close match")
		}
		if _, err := p.expect(lex.KeywordCase, "expected 'case' in match"); err != nil {
			return nil, err
		}
		caseLabel, err := p.parseSwitchCaseLabel()
		if err != nil {
			return nil, err
		}
		labelAccess, ok := caseLabel.(ast.FieldAccessExpr)
		if !ok {
			return nil, p.errorAtCurrent("match case must use qualified enum variant")
		}
		variant := labelAccess.Field
		binding := ""
		if p.match(lex.LeftParen) {
			bindingToken, err := p.expect(lex.Identifier, "expected payload binding name")
			if err != nil {
				return nil, err
			}
			binding = bindingToken.Lexeme
			if _, err := p.expect(lex.RightParen, "expected ')' after payload binding name"); err != nil {
				return nil, err
			}
		}
		if _, err := p.expect(lex.Arrow, "expected arrow after match case"); err != nil {
			return nil, err
		}
		caseScope := p.enterNameScope()
		p.bindValueName(binding)
		value, err := p.parseExpression()
		p.leaveNameScope(caseScope)
		if err != nil {
			return nil, err
		}
		cases = append(cases, ast.MatchCase{Label: caseLabel, Variant: variant, Binding: binding, Value: value})
	}
	p.advance()
	return ast.MatchExpr{Subject: subject, Cases: cases}, nil
}

func (p *parser) parseArrayLiteralExpr() (ast.Expr, error) {
	if _, err := p.expect(lex.LeftBracket, "expected '[' to start array literal"); err != nil {
		return nil, err
	}
	if p.current().Kind == lex.RightBracket {
		p.advance()
		return ast.ArrayLiteralExpr{Elements: []ast.Expr{}}, nil
	}

	var elements []ast.Expr
	for {
		element, err := p.parseLiteralElement(true)
		if err != nil {
			return nil, err
		}
		elements = append(elements, element)

		if !p.match(lex.Comma) {
			break
		}
	}

	if _, err := p.expect(lex.RightBracket, "expected ']' after array literal"); err != nil {
		return nil, err
	}

	return ast.ArrayLiteralExpr{Elements: elements}, nil
}

// parseLiteralElement parses one element of an array, vector or matrix-row
// literal. An element may be followed by `...`, which repeats it:
// `value ... count` stands for count elements, and `value ...` with nothing
// after it fills the rest of an array whose length the surrounding construct
// fixes. fillAllowed says whether the literal can have such a length at all;
// a vector or a matrix row cannot.
//
// `...` is not an operator. It has no meaning outside this position, and it
// neither spreads a collection nor makes a range.
func (p *parser) parseLiteralElement(fillAllowed bool) (ast.Expr, error) {
	element, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	if p.current().Kind != lex.Ellipsis {
		return element, nil
	}
	ellipsis := p.current()
	p.advance()
	switch p.current().Kind {
	case lex.RightBracket:
		if !fillAllowed {
			return nil, p.errorAtToken(ellipsis, "`...` needs a count here, as in `value ... n`; only an array whose length is already fixed can be filled with `value ...`")
		}
		return ast.RepeatExpr{Value: element, Line: ellipsis.Line, Column: ellipsis.Column}, nil
	case lex.Comma:
		return nil, p.errorAtToken(ellipsis, "`value ...` fills the rest of the array, so it is the last element; to repeat a value in the middle, give it a count, as in `value ... n`")
	}
	count, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	if p.current().Kind == lex.Ellipsis {
		return nil, p.errorAtCurrent("`value ... count` takes one count; to repeat a repeated group, nest it, as in `[[value ... n] ... m]`")
	}
	return ast.RepeatExpr{Value: element, Count: count, Line: ellipsis.Line, Column: ellipsis.Column}, nil
}

func (p *parser) parseVectorLiteralExpr() (ast.Expr, error) {
	if _, err := p.expect(lex.LeftBracket, "expected '[' to start vector literal"); err != nil {
		return nil, err
	}
	if p.current().Kind == lex.RightBracket {
		return nil, p.errorAtCurrent("empty vector literals are not supported")
	}
	var elements []ast.Expr
	for {
		element, err := p.parseLiteralElement(false)
		if err != nil {
			return nil, err
		}
		elements = append(elements, element)
		if !p.match(lex.Comma) {
			break
		}
	}
	if _, err := p.expect(lex.RightBracket, "expected ']' after vector literal"); err != nil {
		return nil, err
	}
	return ast.VectorLiteralExpr{Elements: elements}, nil
}

func (p *parser) parseMatrixLiteralExpr() (ast.Expr, error) {
	if _, err := p.expect(lex.LeftBracket, "expected '[' to start matrix literal"); err != nil {
		return nil, err
	}
	if p.current().Kind == lex.RightBracket {
		return nil, p.errorAtCurrent("empty matrix literals are not supported")
	}
	var rows [][]ast.Expr
	var rowCounts []ast.Expr
	repeated := false
	for p.current().Kind != lex.RightBracket {
		if p.current().Kind != lex.LeftBracket && len(rowCounts) > 1 && rowCounts[len(rowCounts)-2] != nil {
			// The row before this point came straight after a count, so it
			// may have been meant as an index into that count.
			return nil, p.errorAtCurrent("expected '[' to start matrix row; a `[` after the count of a matrix row starts the next row, so a count that indexes something is written in parentheses, as in `[0.0, 0.0] ... (counts[i])`")
		}
		if _, err := p.expect(lex.LeftBracket, "expected '[' to start matrix row"); err != nil {
			return nil, err
		}
		if p.current().Kind == lex.RightBracket {
			return nil, p.errorAtCurrent("matrix rows must not be empty")
		}
		var row []ast.Expr
		for {
			element, err := p.parseLiteralElement(false)
			if err != nil {
				return nil, err
			}
			row = append(row, element)
			if !p.match(lex.Comma) {
				break
			}
		}
		if _, err := p.expect(lex.RightBracket, "expected ']' after matrix row"); err != nil {
			return nil, err
		}
		rows = append(rows, row)
		// `[row] ... count` repeats the row.
		var rowCount ast.Expr
		if p.current().Kind == lex.Ellipsis {
			ellipsis := p.current()
			p.advance()
			if p.current().Kind == lex.RightBracket || p.current().Kind == lex.LeftBracket {
				return nil, p.errorAtToken(ellipsis, "a repeated matrix row needs a count, as in `[0.0, 0.0] ... n`")
			}
			count, err := p.parseMatrixRowCount()
			if err != nil {
				return nil, err
			}
			rowCount, repeated = count, true
		}
		rowCounts = append(rowCounts, rowCount)
	}
	p.advance()
	if !repeated {
		rowCounts = nil
	}
	return ast.MatrixLiteralExpr{Rows: rows, RowCounts: rowCounts}, nil
}

func (p *parser) match(kind lex.TokenKind) bool {
	if p.current().Kind != kind {
		return false
	}
	p.advance()
	return true
}

func (p *parser) expect(kind lex.TokenKind, message string) (lex.Token, error) {
	token := p.current()
	if token.Kind != kind {
		if token.Kind == lex.Ellipsis {
			// Wherever something else was expected, `...` is out of place,
			// and saying what it is helps more than naming what was expected.
			return lex.Token{}, p.errorAtCurrent(ellipsisMisplaced)
		}
		return lex.Token{}, p.errorAtCurrent(message)
	}
	p.advance()
	return token, nil
}

// expectTypeClose consumes the '>' that closes a type argument list or a
// dimension qualifier. The lexer reads `>=` as one token, so `Float<m>=x`
// arrives here as a comparison operator. The error says what to write.
func (p *parser) expectTypeClose(message string) (lex.Token, error) {
	if token := p.current(); token.Kind != lex.RightAngle && token.Lexeme == ">=" {
		return lex.Token{}, p.errorAtCurrent(message + "; '>=' is one token, so write a space between '>' and '='")
	}
	return p.expect(lex.RightAngle, message)
}

func isContextualIdentifierToken(kind lex.TokenKind) bool {
	switch kind {
	case lex.KeywordFlow, lex.KeywordState, lex.KeywordStep, lex.KeywordDescend:
		return true
	default:
		return false
	}
}

func (p *parser) isIdentifierLike(kind lex.TokenKind) bool {
	return kind == lex.Identifier || isContextualIdentifierToken(kind)
}

func (p *parser) expectIdentifierLike(message string) (lex.Token, error) {
	token := p.current()
	if !p.isIdentifierLike(token.Kind) {
		return lex.Token{}, p.errorAtCurrent(message)
	}
	p.advance()
	return token, nil
}

func (p *parser) current() lex.Token {
	return p.peek(0)
}

func (p *parser) peek(offset int) lex.Token {
	position := p.position + offset
	if position >= len(p.tokens) {
		return lex.Token{Kind: lex.EOF}
	}
	return p.tokens[position]
}

func (p *parser) advance() {
	if p.position < len(p.tokens) {
		p.position++
	}
}

func (p *parser) errorAtCurrent(message string) error {
	return p.errorAtToken(p.current(), message)
}

func (p *parser) errorAtToken(token lex.Token, message string) error {
	if token.Kind == lex.EOF {
		return fmt.Errorf("%s at end of file", message)
	}
	return fmt.Errorf("%s at %d:%d near %q", message, token.Line, token.Column, token.Lexeme)
}

func binaryPrecedence(kind lex.TokenKind) (int, bool) {
	switch kind {
	case lex.KeywordOr:
		return precedenceOr, true
	case lex.KeywordAnd:
		return precedenceAnd, true
	case lex.EqualEqual, lex.BangEqual, lex.LeftAngle, lex.LeftEqual, lex.RightAngle, lex.RightEqual:
		return precedenceComparison, true
	case lex.Plus, lex.Minus:
		return precedenceAddSub, true
	case lex.At:
		return precedenceMatMul, true
	case lex.Star, lex.Slash, lex.Percent:
		return precedenceMulDiv, true
	default:
		return 0, false
	}
}

const (
	precedenceOr         = 0
	precedenceAnd        = 1
	precedenceComparison = 2
	precedenceAddSub     = 3
	precedenceMatMul     = 4
	precedenceMulDiv     = 5
)

func (p *parser) parseLiteralUnitSuffix(numberToken lex.Token) (dimension.Dimension, bool, error) {
	if p.current().Kind != lex.Identifier {
		return dimension.Zero(), false, nil
	}
	if !tokensAdjacent(numberToken, p.current()) {
		if numberToken.Line != p.current().Line {
			return dimension.Zero(), false, nil
		}
		if _, ok := dimension.FromBaseName(p.current().Lexeme); !ok {
			return dimension.Zero(), false, nil
		}
		// `name:` is a field or argument label, never a unit annotation, so in
		// `Color { R: 0 G: 0 B: 0 A: 255 }` the A after `0` is the next field,
		// not amperes. No Oct syntax places a unit directly before ':'.
		if p.peek(1).Kind == lex.Colon {
			return dimension.Zero(), false, nil
		}
	}
	dim, err := p.parseDimensionSpec()
	if err != nil {
		return dimension.Dimension{}, false, err
	}
	return dim, true, nil
}

func (p *parser) parseDimensionSpec() (dimension.Dimension, error) {
	dim, err := p.parseDimensionProduct()
	if err != nil {
		return dimension.Dimension{}, err
	}
	for p.current().Kind == lex.Slash && p.peek(1).Kind == lex.Identifier {
		p.advance()
		right, err := p.parseDimensionProduct()
		if err != nil {
			return dimension.Dimension{}, err
		}
		dim = dim.Divide(right)
	}
	return dim, nil
}

func (p *parser) parseDimensionProduct() (dimension.Dimension, error) {
	dim, err := p.parseDimensionFactor()
	if err != nil {
		return dimension.Dimension{}, err
	}
	for p.current().Kind == lex.Star && p.peek(1).Kind == lex.Identifier {
		p.advance()
		right, err := p.parseDimensionFactor()
		if err != nil {
			return dimension.Dimension{}, err
		}
		dim = dim.Multiply(right)
	}
	return dim, nil
}

func (p *parser) parseDimensionFactor() (dimension.Dimension, error) {
	unitToken, err := p.expect(lex.Identifier, "expected unit name")
	if err != nil {
		return dimension.Dimension{}, err
	}
	baseDim, ok := dimension.FromBaseName(unitToken.Lexeme)
	if !ok {
		return dimension.Dimension{}, p.errorAtToken(unitToken, fmt.Sprintf("unknown base unit: %s", unitToken.Lexeme))
	}
	exponent := 1
	if p.match(lex.Caret) {
		sign := 1
		if p.match(lex.Minus) {
			sign = -1
		} else if p.match(lex.Plus) {
			sign = 1
		}
		valueToken, err := p.expect(lex.IntLiteral, "expected integer exponent after '^'")
		if err != nil {
			return dimension.Dimension{}, err
		}
		exponent, err = strconv.Atoi(valueToken.Lexeme)
		if err != nil || exponent == 0 {
			return dimension.Dimension{}, p.errorAtToken(valueToken, "expected non-zero integer exponent")
		}
		exponent *= sign
	}
	return baseDim.Pow(exponent), nil
}

func tokensAdjacent(left lex.Token, right lex.Token) bool {
	return left.Line == right.Line && left.Column+len(left.Lexeme) == right.Column
}

func literalSuffixContinuesAsDimensionSpec(next lex.Token) bool {
	switch next.Kind {
	case lex.Star, lex.Slash, lex.Caret:
		return true
	default:
		return false
	}
}

// rejectBuiltinTypeName refuses a declaration named after a type the language
// itself provides and that the lexer does not reserve.
func (p *parser) rejectBuiltinTypeName(name lex.Token, kind string) error {
	if name.Lexeme != ast.OptionTypeName {
		return nil
	}
	return p.errorAtToken(name, fmt.Sprintf("`Option` is the builtin type `Option<T>`; a %s cannot be named Option", kind))
}
