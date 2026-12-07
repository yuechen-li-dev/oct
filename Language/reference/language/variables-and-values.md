# Variables, scope, and value semantics

[Reference home](../README.md) · [Coverage](../coverage.md)

## Overview

Oct bindings are explicit: immutable `let`, mutable `var`.
Assignment is type-checked and exact.
Mutation for structured values is whole-value oriented.

`let` is the default.
Use `var` only when reassignment is required.

## Rules

- `let` creates an immutable binding.
- `var` creates a mutable binding.
- Assignment (`name = expr`) requires a mutable binding.
- Bindings may include explicit type annotations: `let name: Type = expr` and `var name: Type = expr`.
- An annotation decides what the value is: `let x: Float = 1` binds the `Float` equal to one, and `x / 2` is `0.5`. `let x = 1` binds an `Int`. See "Declared types and numeric values" in [Types](types.md).
- Reassignment type must match the binding type exactly, including dimensions and nominal type identity. An `Int` assigned to a `Float` variable is assigned as that `Float`, as the same section describes.
- Record, enum, vector, and matrix updates use whole-value reassignment.
- Array element assignment (`xs[i] = value`) requires `xs` bound with `var`.
- Array element assignment value must match the array element type exactly, with the same exception: an `Int` assigned to an element of a `Float` array is assigned as that `Float`.
- Assignment never changes a binding's declared/inferred type.

## Package-level bindings

A package-level `let` names an immutable value whose initializer must be
evaluated during type checking. It is visible across the source files of
its own package, including in functions and flows. Initializers can refer
to other bindings in that package in any declaration order. Dependency
cycles and duplicate package names are errors. Local bindings can shadow
a package binding under the usual lexical scope rules.

The initial subset includes finite `Float`, `Int`, `Bool`, and `String`
values, checked units, scalar operators, and ordinary records or record-shaped
concepts composed of these values. Use record construction and field access
to group related data. Calls, arrays, and refined values are outside this
subset. There is no runtime initialization and no package-level `var`.

```oct
package Main

concept RadioSpec {
    Bandwidth: Float<Hz>
    SampleRate: Float<Hz>
}

let ReferenceRadio = RadioSpec {
    Bandwidth: 56000000.0Hz
    SampleRate: 61440000.0Hz
}

fn Main() -> Float<Hz> {
    Require(ReferenceRadio.Bandwidth <= ReferenceRadio.SampleRate)
    return ReferenceRadio.Bandwidth
}
```

## Scope and value ownership

A local binding is visible after its initializer through the end of its
lexical block. Its initializer reads the surrounding scope before the new
binding becomes visible. Nested blocks and loop bodies keep their locals local; a `for`
counter does not replace an outer variable with the same spelling.

An anonymous function sees its parameters, explicitly listed captures, and
global/package names. It does not infer a lexical capture; see
[function values](function-values.md).

`var` permits rebinding and supported indexed array writes. It does not turn a
record into a mutable object or make two array variables share writable
elements. Rebind a record to an immutable `with` update. A FLOW's `board` is
the separate surface for behavior-owned persistent field writes.

## Examples

Preferred (`let` default):

```oct
package Main

fn Main() -> Int {
    let base = 40
    let offset = 2
    return base + offset
}
```

Use `var` when reassignment is needed:

```oct
package Main

fn NextPowerOfTwo(n: Int) -> Int {
    var v = 1
    while v < n {
        v = v * 2
    }
    return v
}
```

Side-by-side contrast:

Typed mutable binding (including typed empty arrays):

```oct
package Main

fn Main() -> Int {
    var samples: Float<Hz>[] = []
    samples = [60.0Hz, 120.0Hz]
    return Len(samples)
}
```

```oct
package Main

fn LetVsVar(limit: Int) -> Int {
    let start = 1

    var running = start
    while running < limit {
        running = running + 1
    }

    return running
}
```

Valid (whole-value and array mutation):

```oct
package Main

record Point { X: Int Y: Int }

fn Main() -> Int {
    var p = Point { X: 1 Y: 2 }
    p = Point { X: 3 Y: p.Y }

    var xs = [1, 2]
    xs[0] = 5
    return xs[0] + p.X
}
```

Invalid (`let` reassignment):

```oct
package Main

fn Main() -> Int {
    let x = 1
    x = 2
    return x
}
```
