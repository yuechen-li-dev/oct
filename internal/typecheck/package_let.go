package typecheck

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/yuechen-li-dev/oct/internal/ast"
)

func (c checker) checkLetValue(scope *scope, node ast.LetStmt, ctx functionContext) (Type, error) {
	var expected *Type
	if node.TypeHint != nil {
		resolved, err := c.resolveNonReturnType(*node.TypeHint)
		if err != nil {
			return Type{}, err
		}
		resolved = localUIType(resolved, ctx)
		expected = &resolved
	}

	value, err := c.checkExprWithExpected(scope, node.Value, ctx, expected)
	if err != nil {
		return Type{}, err
	}
	if value.Fallible {
		return Type{}, errors.New(unhandledFallibleMessage(node.Value))
	}
	if value.ValueType.Base == BaseTypeVoid {
		return Type{}, errors.New("Void result cannot be used as a value")
	}
	if expected == nil {
		return value.ValueType, nil
	}
	if !isAssignable(value.ValueType, *expected) {
		if !c.isRefinedExpected(*expected) {
			return Type{}, fmt.Errorf("expected %s, got %s", *expected, value.ValueType)
		}
		if err := c.admitRefined(scope, node.Value, value.ValueType, *expected); err != nil {
			return Type{}, err
		}
	}
	return *expected, nil
}

func conformConstant(value constantValue, typ Type) constantValue {
	if typ.Base == BaseTypeFloat && !typ.IsArray && value.kind == constantInt {
		value.kind = constantFloat
		value.real = float64(value.integer)
	}
	return value
}

func (c checker) checkPackageLets(declarations []ast.PackageLetDecl, imports []string) (*scope, map[string]ast.Expr, error) {
	if len(declarations) == 0 {
		return nil, nil, nil
	}
	scope := newScope(nil)
	literals := make(map[string]ast.Expr, len(declarations))
	byName := make(map[string]ast.PackageLetDecl, len(declarations))
	for _, decl := range declarations {
		if slices.Contains(imports, decl.Name) {
			return nil, nil, packageLetError(decl, fmt.Errorf("name conflicts with an imported package"))
		}
		_, isValue := byName[decl.Name]
		_, isType := c.typeNames[decl.Name]
		_, isFunction := c.functions[decl.Name]
		_, isFlow := c.flows[decl.Name]
		if isValue || isType || isFunction || isFlow {
			return nil, nil, packageLetError(decl, errors.New("duplicate package declaration"))
		}
		byName[decl.Name] = decl
	}
	var path []string
	var resolve func(string) error
	resolve = func(name string) error {
		if _, done := literals[name]; done {
			return nil
		}
		decl := byName[name]
		if start := slices.Index(path, name); start >= 0 {
			cycle := append(slices.Clone(path[start:]), name)
			return packageLetError(decl, fmt.Errorf("cyclic initializer: %s", strings.Join(cycle, " -> ")))
		}
		path = append(path, name)
		defer func() { path = path[:len(path)-1] }()

		var dependencies []string
		if err := collectPackageLetDependencies(decl.Value, &dependencies); err != nil {
			return packageLetError(decl, err)
		}
		for _, dependency := range dependencies {
			if _, exists := byName[dependency]; !exists {
				return packageLetError(decl, fmt.Errorf("unknown package let %q in initializer", dependency))
			}
			if err := resolve(dependency); err != nil {
				return err
			}
		}
		typ, err := c.checkLetValue(scope, decl.LetStmt, functionContext{name: decl.Name, sourcePath: decl.SourcePath})
		if err != nil {
			return packageLetError(decl, err)
		}
		value, known := c.evalConstantExpr(scope, decl.Value)
		if !known {
			return packageLetError(decl, errors.New("initializer cannot be evaluated at compile time"))
		}
		value = conformConstant(value, typ)
		literal, err := c.packageLetLiteral(value, typ)
		if err != nil {
			return packageLetError(decl, err)
		}
		scope.define(name, typ, false)
		scope.defineConstant(name, value)
		literals[name] = literal
		return nil
	}
	for _, decl := range declarations {
		if err := resolve(decl.Name); err != nil {
			return nil, nil, err
		}
	}
	return scope, literals, nil
}

func packageLetError(decl ast.PackageLetDecl, err error) error {
	return fmt.Errorf("%s:%d:%d: package let %s: %w", decl.SourcePath, decl.Line, decl.Column, decl.Name, err)
}

func collectPackageLetDependencies(expr ast.Expr, dependencies *[]string) error {
	switch node := expr.(type) {
	case ast.IntegerLiteral, ast.FloatLiteral, ast.BoolLiteral, ast.StringLiteralExpr:
		return nil
	case ast.IdentifierExpr:
		*dependencies = append(*dependencies, node.Name)
		return nil
	case ast.ParenExpr:
		return collectPackageLetDependencies(node.Inner, dependencies)
	case ast.UnaryExpr:
		return collectPackageLetDependencies(node.Operand, dependencies)
	case ast.BinaryExpr:
		if err := collectPackageLetDependencies(node.Left, dependencies); err != nil {
			return err
		}
		return collectPackageLetDependencies(node.Right, dependencies)
	case ast.FieldAccessExpr:
		return collectPackageLetDependencies(node.Target, dependencies)
	case ast.RecordLiteralExpr:
		for _, field := range node.Fields {
			if err := collectPackageLetDependencies(field.Value, dependencies); err != nil {
				return err
			}
		}
		return nil
	case ast.CallExpr:
		return errors.New("function calls are not supported in a package let initializer")
	default:
		return errors.New("initializer must use scalar literals, record literals, package lets, field access, or scalar operators")
	}
}

func (c checker) packageLetLiteral(value constantValue, typ Type) (ast.Expr, error) {
	if value.kind == constantRecord {
		record, ok := c.lookupRecord(typ.Name)
		if !ok || record.isTable || typ.IsArray {
			return nil, fmt.Errorf("type %s is not supported in a package let", typ)
		}
		fields := make([]ast.RecordLiteralField, 0, len(record.fieldOrder))
		for _, name := range record.fieldOrder {
			expr, err := c.packageLetLiteral(value.fields[name], record.fields[name])
			if err != nil {
				return nil, fmt.Errorf("field %s: %w", name, err)
			}
			fields = append(fields, ast.RecordLiteralField{Name: name, Value: expr})
		}
		return ast.RecordLiteralExpr{TypeName: typ.Name, Fields: fields}, nil
	}
	if typ.Name != "" || typ.IsArray {
		return nil, fmt.Errorf("type %s is not supported in a package let", typ)
	}
	switch value.kind {
	case constantBool:
		return ast.BoolLiteral{Value: value.boolean}, nil
	case constantString:
		return ast.StringLiteralExpr{Value: value.text}, nil
	case constantInt:
		return ast.IntegerLiteral{Value: strconv.FormatInt(value.integer, 10), Dimension: typ.Dimension, HasUnit: !typ.Dimension.IsDimensionless()}, nil
	case constantFloat:
		if math.IsNaN(value.real) || math.IsInf(value.real, 0) {
			return nil, errors.New("initializer produced a non-finite Float")
		}
		text := strconv.FormatFloat(value.real, 'g', -1, 64)
		if !strings.ContainsAny(text, ".eE") {
			text += ".0"
		}
		return ast.FloatLiteral{Value: text, Dimension: typ.Dimension, HasUnit: !typ.Dimension.IsDimensionless()}, nil
	default:
		return nil, fmt.Errorf("type %s is not supported in a package let", typ)
	}
}
