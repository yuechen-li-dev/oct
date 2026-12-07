# Packages and imports

[Reference home](../README.md) · [Coverage](../coverage.md)

## Overview

Packages define code boundaries and import resolution.
Imports are explicit and qualified.
Package loading is directory-based.

## Rules

- Package declaration form is `package Name`.
- Import form is `import Name`.
- Imported package members are referenced with qualification (`Name.Symbol()` / `Name.Type.Member`).
- M0 namespace-style calls are exactly two segments (`Namespace.Function(...)`).
- M0 has no wildcard imports and no `using static`.
- One directory corresponds to one package name.
- [Package-level `let` bindings](variables-and-values.md#package-level-bindings)
  are visible across the declaring package. This form does not export values
  through package-qualified syntax.
- Source files in one package directory must declare the same package name.
- Imports resolve through one canonical resolver used by `.oct` and `.octest`.
- Resolver search order is deterministic:
  1. active package root sibling (`<active-root>/<ImportName>`)
  2. repository library roots when present (`<repo>/Libraries/<ImportName>`, then `<repo>/Packages/<ImportName>`)
- The repository root for import resolution is the nearest ancestor that contains `Libraries/`, found by walking upward from the active root.
- An ancestor passed on the way that contains only `Packages/` is searched before the repository root. A nested `Packages/` directory adds packages; it does not hide the repository's `Libraries/`.
- When no ancestor contains `Libraries/`, the nearest ancestor that contains `Packages/` is the repository root.
- `manifest.oct` is package metadata, not a regular source file.
- When manifest mode is active for a root, every loaded package directory must include `manifest.oct`.
- When manifest mode is not active, `manifest.oct` is optional.
- Package dependency metadata is declared by `fn Manifest() -> PackageManifest`. See [oct pkg](../tooling/packages-and-dependencies.md).
- `oct run`, `oct build`, `oct test`, and `oct artifact` all use the same resolver behavior.

## Examples

Valid:

```oct
package Main

import Physics

record SolveConfig {
    Method: Physics.Method
}

fn Main() -> Int {
    let cfg = SolveConfig {
        Method: Physics.Method.Euler
    }
    if cfg.Method == Physics.Method.Euler {
        return 0
    }
    return 1
}
```

Invalid:

```oct
package Main

fn Main() -> Int {
    return Distance(3, 4)
}
```
