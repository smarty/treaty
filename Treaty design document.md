# Treaty: design document

Sep 28, 2026 · @Timothy Eckstein

> **Renamed Sep 29, 2026.** The tool was called Contract Map, with the binary `cmap`. It is now Treaty: the binary is `treaty`, the config file is `treaty.yaml` and the workspace is `.treaty/`.

## Summary

Treaty is a tool, written in Go, that reads a codebase into one graph, held in memory in the model of a small diagram language, AutoPen (formerly CML). Everything else is drawn from that graph: a hexagonal map for reviewers, mechanical scores, scoped context slices for coding agents, and design files, scaffolded from existing code, where people sketch new modules and contracts before the code exists. Every score must come from static analysis, never from a model's judgment.

The tool is ephemeral. It exists for code review, for thinking through a design and for working alongside a coding agent, not for communicating design between team members. It builds the graph from the tree, scores it and serves what was asked for, keeping everything in memory. A one-shot command discards it on exit, and the live server discards it when it stops. Nothing it writes is ever tracked in git.

It is used in two ways. In code review, it shows what a pull request changes in the architecture. While working with an agent, it runs as a live server: the person watches the map update in a browser as code is edited, and the agent uses the same graph through MCP tools to decide where to work without reading the whole codebase. See Live map and MCP server.

The graph's nodes are contract symbols (exported functions, methods, interfaces, types, values) grouped into modules, which a config file places into the layers, boundaries or stars of the architecture the team chose: hexagonal, clean, layered, vertical, modular monolith or snowflake. Its scores answer three questions about a change: did a contract change, did a dependency break the architecture's rules, and did stability shift.

**For Claude Code in planning mode.** Treat this document as the spec, and the HTML mockup of the imaginary repo `smarty/injection` PR #142 as the reference for the visual layer. Plan against the phases in the delivery plan, in order; each phase ends with acceptance checks that can be run. Where this document leaves a choice open, it says so in Risks and open questions; raise those in the plan rather than deciding silently. Keep the tool's own code hexagonal, since it should pass its own checks.

## Problem, goals, non-goals

Agents now produce diffs faster than humans can review them, and line-based review tools rank a 600-line refactor the same as a one-line breaking signature change. Line coverage can read 100% while behavior at the contract goes untested. Agents also sprawl: without an architectural map they read and edit far more of the codebase than a task needs.

**Goals**

1. Rank every change in a diff by contract impact, so reviewers see breaking changes and layer violations first.
2. Enforce the rules of the architecture a team declares in a checked-in config, failing the check on any dependency that breaks them. Six architectures are supported: hexagonal, clean, layered, vertical, modular monolith and snowflake.
3. Render an interactive map that stays legible at 50 modules and 2,000 contract symbols through aggregation and semantic zoom.
4. Export a context slice per symbol or module that gives an agent the contracts it needs and nothing else.
5. Let people design new features in AutoPen, then check the design against the code as it is built.
6. Support languages through one extractor interface, each with a small hand-written contract scanner and no language treated as a special case. Version 1 supports Go, JavaScript, TypeScript, Python and C#.

**Non-goals**

- No AI-generated scores, summaries or risk labels anywhere in the scoring path.
- No tracked outputs. The graph, scores, maps and design files are never committed, and the tool is not a way to hand designs between people.
- Not a UML or C4 replacement and no free-form canvas; every diagram is AutoPen, generated from code or written as a design that is checked against code.
- No runtime tracing; static analysis only. Edges hidden by dependency injection are out of scope.
- Treaty does not choose an architecture. Knowing which one fits the codebase is the team's job; the tool checks the one they declare.
- No strict layering. In the layered architecture a layer may use every layer below it. Whether a team also forbids skipping a layer is a team decision, not a rule the tool enforces.
- No test-strength scoring for now. Contract-scoped mutation testing was deferred on Sep 29, 2026 and may return later.
- Go, JavaScript, TypeScript, Python and C# only in version 1. Other languages follow later, each through its own contract scanner behind the same extractor interface.

## Core concepts

Three terms carry the whole design: layer, contract symbol and change kind. Each is defined so a program can compute it.

**Modules.** *Decided Oct 15, 2026.* A module is the language's own unit of import: a Go package, or a JavaScript, TypeScript, Python or C# directory. Rules, ids, diffs, metrics and slices are per module, and nothing above a module ever changes them. Grouping several packages into one module was rejected: a module's id would change whenever the config did, breaking saved positions, designs and agent targets, and dependencies between the grouped packages would vanish from the rules. Larger units are drawn and measured above modules instead. On the map, directories become groups (see Map), and a group's metrics measure its modules taken together. Where a unit is not one directory, such as a feature spread across `web/orders` and `store/orders`, it is a boundary of the vertical or modular architecture. Named groups that are not directories were left out of the layer architectures: within one layer a directory already is the group, and a unit that spans layers has nowhere to be drawn in rings or bands.

**Layers.** Every module has exactly one placement, assigned by path globs in the config: a layer, a boundary (with a layer inside it when the architecture has one), a star's core or spoke, shared, composition or unclassified. The architecture decides which placements may depend on which; see Architectures. The hexagonal architecture works like this. A dependency may point inward or sideways, never outward.

| Layer | Rank | May depend on | Expected stability |
| --- | --- | --- | --- |
| Domain | 0 | Domain | Instability near 0 |
| Application (including ports) | 1 | Domain, Application | Middle; port modules abstract |
| Adapter | 2 | Domain, Application | Instability near 1 |
| Composition | 3 | Everything | Nothing may depend on it |
| Unclassified | none | Anything, flagged | Reported as its own finding |

Adapters carry a side, driving (callers such as CLIs and code generators) or driven (infrastructure such as reflection and logging), which sets whether they render on the left or right of the map.

Composition is the composition root: the code that builds concrete adapters and wires them into the core, usually `main`. It must import every adapter, so it cannot live inside the hexagon without breaking the adapter rule. It is the only exception to the adapter rule: it may depend on every layer, adapters included, and a dependency on composition from any other layer is a violation. An adapter built on another adapter is always a violation, even when it is ordinary layered infrastructure; the fix is to move the shared code inward or to wire the two together in composition. On the hexagonal map, composition has its own half ring around the left of the adapters; on the clean map, it shares the left of the outer ring, at its far left. Each composition module has a double outline.

**Contract symbol.** An exported function, method, interface, type or package-level value. A type is part of the contract only if it is exported or appears in an exported signature. Everything else is internal and is scored only through the contracts that reach it.

**Change kinds.** Each symbol in a diff gets exactly one kind, from a signature comparison rather than a text diff.

| Kind | Glyph | Meaning | Default review weight |
| --- | --- | --- | --- |
| Breaking | ! | Signature or method set changed incompatibly | Highest |
| Contract changed | Δ | Signature changed compatibly, such as a new enum value or field | Medium |
| Added | + | New symbol | Medium |
| Implementation only | \~ | Body changed, signature identical | Low |
| Removed | − | Symbol deleted | Treated as breaking if it was exported |
| Moved | → | An exported symbol removed from one place and added in another, as one change | Treated as breaking, unless it moved out of an entry module |

Nothing can import an entry module, such as a Go `main` package, so its removals are not listed, its breaking changes are implementation changes, and a move out of it breaks no one. A breaking change or removal in a private module, one only the repository can import such as a Go `internal` package, is **absorbed** when every dependent changed in the same diff. An absorbed change is still breaking and still fails `fail_on: [breaking]`, but it ranks medium rather than high, since every caller it could break is already in the diff.
| Unchanged | none | No change | Not listed |


## Architectures

*Decided and built Sep 29, 2026.*

Treaty checks one architecture per repository, named by `architecture:` in `treaty.yaml`; without it, there is no architecture. Choosing the architecture is the team's decision. Treaty checks the declared one and never recommends another. [configuration.md](configuration.md) is the reference for every key; this section explains the design.

*Boundaries decided Oct 14, 2026.* Vertical slices and modular contexts were one concept under two names, each a directory per match of a glob, with globs inside them relative to that directory. They are now **boundaries**: named groups of modules, each with globs of its own, so one boundary can gather `web/orders` and `store/orders`. "Slice" stays the name of what an agent is given, and the vertical architecture is named `vertical`.

Every architecture is built from the same few rules, so the engine stays small:

- **Ranked layers.** Layers run innermost, or lowest, first. A layer may depend on itself and every layer inside or below it, never outward or upward. Layering is always relaxed: skipping a layer is allowed.
- **Isolation.** Peers may not depend on each other: hexagonal adapters, boundaries in vertical, and the internals of boundaries in modular.
- **Composition.** In every architecture but snowflake, composition may depend on everything, and nothing may depend on it. In snowflake, composition is assembly, done by assemblers in the core of each star.
- **Shared code.** In vertical and modular, every boundary may use shared code, and shared code may use only shared code.
- **Public surface.** In modular, another boundary may use only a boundary's public packages.
- **No cycles.** In modular, boundaries may not depend on each other in a cycle.
- **Stars.** In snowflake, contracts use only contracts of their own star and its ancestors; an engine uses those contracts and its own star's engines; an assembler wires its star's core and spokes and uses each child branch's core and its ancestors' contracts; a spoke uses its own leaf, its star's contracts and engines and every ancestor's contracts, never an assembler; nothing runs sideways.

| Architecture | Config | Rules | Map |
| --- | --- | --- | --- |
| None (default) | `architecture: none`, no `architecture:` key, or no `treaty.yaml`; nothing else | Every dependency is allowed; contracts and changes are still checked | One region holding every module |
| Hexagonal | `architecture: hexagonal`; `layers:` with `composition`, `domain`, `application` and `adapter` (`driving`, `driven`) | Inward only; no adapter uses another adapter | Rings: domain, application, adapters, and a half ring of composition on the left; driving left, driven right |
| Clean | `architecture: clean`; `layers:` from `entities`, `use_cases`, `interface_adapters` and `frameworks`, in any order; `composition:` | Inward only | Four rings, entities in the center |
| Layered | `architecture: layered`; `layers:` in order, top to bottom, any names; `composition:` | A layer may use itself and every layer below it | Horizontal bands, the top layer highest |
| Vertical | `architecture: vertical`; `boundaries:` mapping names to globs; `shared:`; `composition:`; optional `layers:` inside every boundary, top to bottom | A boundary may use itself and shared code, never another boundary; inside a boundary, layers as for layered | A column per boundary; with layers, a grid of boundaries by layer. Composition spans the top, shared code the bottom |
| Modular monolith | `architecture: modular`; `boundaries:`; `public:` globs, by default the top of each boundary glob; `shared:`; `composition:` | A boundary may use its own packages, other boundaries' public packages and shared code; no cycles between boundaries | An island per boundary; public packages have a bold outline |
| Snowflake | `architecture: snowflake`; `stars:` mapping each star's directory to the directories of its `contracts`, `assemblers` and `engines` (`orchestrators` read as `assemblers`, deprecated); `.` required; no `composition:` | Contracts use only contracts of their own star and its ancestors, and stay pure; an engine uses those contracts and its star's engines; an assembler uses its star's core and spokes, each child branch's core and its ancestors' contracts; a spoke uses its own leaf, its star's contracts and engines and every ancestor's contracts, never an assembler; nothing sideways, not even between sibling cores | Each star's contracts in an inner hexagon inside the band of its assemblers and engines, its spokes on a ring around them, and each branch a smaller star in its parent's ring; no composition ring |

Every glob is relative to the repository root, in boundaries, layers and `public` alike, so a glob reads the same wherever it appears. For layered, hexagonal and clean, a glob that is exactly a module's path wins over every wildcard, so one package can be placed apart from its directory's glob; otherwise composition is matched first, then the layers in order. For vertical and modular, composition comes first, then shared, then boundaries; of the boundaries that match, the most specific glob wins, by exact path and then by its count of literal segments. Boundaries that tie leave the module in none of them, ambiguous and unchecked, and `ambiguous_boundaries` reports it. Specificity rather than order decides, because a YAML map's order should not carry meaning and reordering it would silently move code. A module in a boundary that matches none of its layers is unclassified. Settings an architecture does not use, such as `shared:` for layered, are an error rather than ignored, so a mistaken config fails loudly.

Examples:

```yaml
architecture: layered
composition: ["cmd/**"]
layers:            # top to bottom
  presentation: ["internal/web/**"]
  business:     ["internal/service/**"]
  data:         ["internal/store/**"]
```

```yaml
architecture: vertical
composition: ["cmd/**"]
shared:      ["internal/platform/**"]
boundaries:
  orders:  ["**/orders/**"]
  billing: ["web/billing/**", "store/billing/**"]
layers:            # optional, inside every boundary, top to bottom
  api:   ["web/**"]
  store: ["store/**"]
```

```yaml
architecture: modular
composition: ["cmd/**"]
shared:      ["internal/platform/**"]
boundaries:
  orders:  ["internal/orders/**"]
  billing: ["internal/billing/**"]
public:      ["internal/*", "**/api/**"]
rules:
  fail_on: [breaking_changes, layer_violation, dependency_cycles, unclassified, ambiguous_boundaries]
```

```yaml
architecture: snowflake
stars:             # each star's directory -> its contracts, assemblers and engines
  .:
    contracts:  ["internal/contracts"]
    assemblers: [".", "cmd/guardprobe", "internal/assembly"]
    engines:    ["internal/executor"]
  internal/blocks:
    contracts:  ["internal/blocks/contracts"]
    assemblers: ["internal/blocks/kit"]
  internal/gate:
    contracts:  ["internal/gate/contracts"]
    assemblers: ["internal/gate/pipeline"]
```

*Snowflake decided Oct 16, 2026; revised Oct 17, 2026; third version Oct 19, 2026.* The snowflake treats a repository as a recursive star. Every star is a directory with a core: a region of the map, never a package name, that holds the star's contracts (interfaces, value types and their pure methods, errors and constants), its assemblers, which compose (the public API, an assembly or factory, a kit, a main package), and its engines, which run policy over contracts only (an executor, a pipeline of ports). Composition is assembly, so there is no composition region: main packages, factories and the public API are assemblers in the core of their star. Every other child of a star that holds a package is a spoke: a leaf, or a branch, a star of its own. S is the innermost star holding a package, and its ancestors are its parent, its parent's parent and so on up to the root. The allowed dependencies, and nothing else: contracts use only the contracts of S and of its ancestors; an engine uses the contracts of S and its ancestors and S's other engines; an assembler uses S's whole core, S's spokes, to wire them, the core of each child branch and its ancestors' contracts; a spoke uses its own leaf, S's contracts and engines and the contracts of every ancestor, and never an assembler, of its own star or any other. Nothing runs sideways: no spoke uses another, sibling branches' cores never use each other, and nothing reaches into another star beyond these allowances.

The first version let a spoke use the core of every star around it, and kept a composition region outside the stars. The second dropped both, and limited every core to one level of reach, so what a branch's spokes needed from above came through the branch's own contracts, re-exported. It also lumped composition roots and engines together as orchestrators, and let a spoke use any orchestrator of its star, which allowed laundering: a leaf reached a sibling leaf through an orchestrator that exposed it. The third splits the orchestrators into assemblers and engines, so a spoke may use an engine, which depends only on contracts, but never an assembler, which wires spokes; and it lets a spoke use the contracts of every ancestor directly, so branches no longer need alias re-exports to stay in step. A leaf declares the interfaces it consumes; spokes use ancestor contracts directly; there are no re-exports. Contracts lost the second version's reach into a child branch's contracts: what a star and its branch share belongs in the star's contracts.

Dependency inversion is the mechanism, not something the rule forbids. A spoke depends on interfaces in contracts, its star's or an ancestor's; an assembler binds the implementations. In Go a spoke may also declare its own small interface that a sibling's type satisfies structurally without either importing the other: Treaty sees no dependency there, and the `allowed` tool's ports hint finds such structural implementations, through aliases too, without adding dependency edges.

The idea belongs to an old genus of recursive, parent-wired component architectures. Presentation-Abstraction-Control (Coutaz, 1987) and Hierarchical MVC (Cai, Kapila and Pal, 2000) arrange a system as a hierarchy of agents or triads that talk only through their parent. Darwin (Magee, Dulay, Eisenbach and Kramer, 1995) and Fractal (Bruneton, Coupaye, Leclercq, Quéma and Stefani; ObjectWeb, now OW2) describe composite components whose bindings are declared by the component that holds them. Koala (van Ommering, van der Linden, Kramer and Magee, Philips, IEEE Computer, 2000) is the closest relative: compound components with provides and requires interfaces, bound by the component around them, and checked when the product is built. Within one level, the Mediator pattern (Gamma, Helm, Johnson and Vlissides, 1994) has colleagues that refer only to the mediator, and hexagonal ports and adapters (Cockburn, 2005) declare ports inward and hand implementations in. The snowflake is its own species: it has no component language and checks plain imports in Go, TypeScript, JavaScript and Python, and in C# the references between directories, since a C# `using` names a namespace, not a module; it puts a core region with contracts, assemblers and engines at every level; it lets spokes use ancestor contracts but never an assembler; it allows no sideways dependency, not even between sibling cores; it leaves the wiring in code, in assemblers; and its exceptions are named edges with reasons.

The choices it forces:

- **Stars and entries are declared, spokes are found.** `stars:` lists each star's directory with the directories of its contracts, assemblers and engines, any list empty or missing, and every other child holding code is a spoke. A new directory is a leaf the moment it holds code, so it is checked at once and cannot hide a sideways dependency by being left out. Turning a leaf into a branch is one entry. Moving between spokes means moving files, so the map's moves are into the lists of a module's own star, between them, and out to its own spoke.
- **`orchestrators` is deprecated, not refused.** It is read as `assemblers`, and the check notes the star, so a second-version file keeps working while it is renamed and its engines are moved to `engines`. A star may not list both.
- **Look-through.** A directory that holds no package and is not a star, such as `internal/` or `cmd/`, is looked through: its children are spokes of the enclosing star. A package that appears in such a directory above a declared star or entry is a misfit, and fails the working tree's check outright; a base revision with a misfit is still compared, its misfit directories looked through, so a change that fixes one can be reviewed.
- **The root is `.`, and a star's own package must be listed.** The repository is always the root star, so nothing lies outside the stars. A star's own package with code goes in one of its lists; until it is listed it is unclassified.
- **A core role covers exactly the package its entry names.** An entry is a directory, never a glob, naming one package: the star's own, or one below it, reached through directories that hold no package or through other entries. A package strictly beneath an entry that no entry names is unclassified and noted, so a helper cannot inherit an assembler's or an engine's rights by being nested in it; entries may nest, each in its own role. The exception is a star's own directory listed as core: the packages under it are its spokes. Each directory is listed once, in one list of one star; an entry may not lie outside its star, inside a branch, around a star or inside a spoke.
- **Contracts use only contracts, of their own star and its ancestors,** never an assembler, an engine or a spoke, not even of their own star, and never a branch's contracts. What an assembler or engine does is declared in contracts and implemented by it.
- **Contracts are pure.** A contracts package imports only the standard library, and of it never `net` or what lies under it, `os/exec`, `os/signal`, `syscall`, `unsafe`, `plugin` or cgo's `C`; it declares no package-level variable but the blank identifier and sentinel errors named `Err...` made by `errors.New` or `fmt.Errorf`. Breaking this is `impure_contracts`, a finding of its own, on in `fail_on` by default for a snowflake, with each impurity its own target for `rules.ignore`. Purity is read from Go.
- **What Go builds is what is checked.** Test files are read, internal and external test packages alike, and their imports checked as the package they test, marked as from a test; `rules.tests: skip` opts out, and it is the default outside snowflake, where tests were never read. Only files under `//go:build ignore` are left out, since every other constraint holds in some build. An import of a package Treaty does not read, in a directory starting with `_` or `.`, `vendor` or `testdata`, which Go builds when imported, is unclassified, naming the importer. Every `//go:linkname` is a `layer_violation` naming its target, since it links past every import.
- **Exceptions only through `rules.ignore`.** A dependency accepted for now is a `layer_violation` entry with its fingerprint and a required reason, like any other boundary violation. There is no new mechanism and no quota, since a quota hides which dependencies are accepted and why.
- **Violations name the rule they break.** They are layer violations, each naming the regions (`contracts E`, `assembler E`, `engine E`, `leaf L`), the rule, such as "a spoke never uses an assembler" or "contracts use only contracts of their own star and its ancestors", and what to do. There is no cycle rule; Go refuses a cycle of packages when it builds, and in TypeScript, JavaScript and Python an assembler a leaf imports back is reported, since a spoke never uses an assembler. C# is both: one project builds with a cycle between its directories, which is reported as in TypeScript, and MSBuild refuses a cycle of project references, as Go refuses one of packages. Placement is deterministic, so nothing is ambiguous.
- **Released in v0.5.0.** Earlier releases do not know the snowflake.

For snowflake, `treaty init` starts at `.`, which fits every tree. In each star it groups the modules by position, looking through directories that hold no package; takes as contracts the shallowest positions named `contracts`, `ports`, `api`, `model`, `domain`, `types`, `interfaces` or `core`, else the sinks two or more others use; makes a branch of each directory that groups two or more positions and has contracts of its own; and promotes the rest by the rules: a core package that imports a spoke is an assembler, and one that imports only contracts is an engine. The own package is an assembler when it imports a spoke, an engine when it imports only contracts, and contracts otherwise, since it must be listed; a main package that imports a spoke or the own package is an assembler; a position named like `assembly`, `factory`, `executor` or `pipeline` is an assembler or an engine by what it imports; and an unnamed position that imports two or more spokes is an assembler only when no spoke uses it, since a spoke may not use an assembler. The second version promoted any package that used two spokes, which hid its sideways dependencies behind an orchestrator other spokes could use. Every package nested in a core position is listed with the position's role, since a role covers exactly the package it names. Code written with sideways dependencies cannot be fitted without moving it, so the draft is not violation-free by construction: its header lists each star, counts the dependencies that break the rules by kind, flags packages named `core`, since core is a region, and names what a star with no contracts or no assemblers lacks. Its `fail_on` includes `impure_contracts`.

**Proposing a config.** `treaty init --architecture <name>` fits the code to the named architecture. For hexagonal, clean and layered it places modules by the shape of the import graph, so the proposal has no violations. For vertical and modular it looks for the directory whose children depend on each other least and makes each child a boundary named after it, with the glob `<child>/**`; for vertical, a child that other children use becomes shared, along with whatever it uses. Outside that directory, programs and modules that use boundaries are composition, and modules only used by boundaries are shared. Directory names such as `features` or `modules` only break ties. Every draft fails on every rule that applies to its architecture, `unclassified` included, so code nobody placed is noticed.

**Agents.** `overview` states the architecture's rules in one paragraph, `allowed` names the rule a dependency would break, and a slice's `may_depend_on_layers` lists what the target may use: layer names, or its own boundary and shared code, or its boundary, other boundaries' public packages and shared code. In snowflake, `overview` adds the star tree, a slice adds the target's star and role, the cores it may use, the leaves an assembler wires and what it must never use, and a refusal from `allowed` names the ports the source may use that something in the target's spoke or branch already implements or satisfies structurally. `overview`, `allowed` and `design_check` describe the third snowflake's rules: a leaf declares the interfaces it consumes; spokes use ancestor contracts directly; there are no re-exports.

## System architecture

The tool is itself hexagonal: a pure Go core that never calls a parser or git directly, with every side effect behind a port. That keeps the core testable with fakes and lets the tool pass its own layer check, with Go's `internal/` packages enforcing some of the boundaries.

Treaty doesn't need a full parser, only contracts: package clauses, imports, top-level declarations and their signatures, struct fields and interface method sets. Bodies only need scanning for the identifiers that become reference edges. So each language gets a small hand-written contract scanner instead of a general-purpose grammar:

- **A lexer** that knows the language's tokens, comments and string forms. For Go it also inserts semicolons at line ends, so declaration boundaries fall out of the token stream. For JavaScript and TypeScript it marks the first token of each line instead, which stands in for automatic semicolon insertion, tells regular expressions from division and JSX from less-than by what came before, and keeps only the tag names and embedded expressions of JSX.
- **A declaration reader** that walks top-level declarations and renders signatures in AutoPen form. It skips bodies as balanced brackets and never parses an expression or statement.
- **A reference scan** over each declaration's tokens that resolves `pkg.Name` through imports, `recv.Name` through the receiver's type, and bare identifiers within the module.

The language scanners sit together under `internal/adapters/language/`, one package each, and the composition root merges their graphs. JavaScript and TypeScript share one scanner:

- **Modules are directories.** As with Go packages, a module is a directory: `ts` when it holds any TypeScript file and `js` otherwise, so a mixed directory is one module. A directory's `package.json` is its manifest.
- **Contracts are exports.** `export` declarations, export lists, `export default`, and CommonJS `module.exports` and `exports.name` assignments make contracts. A declaration exported by a later list gets `export` written ahead of its signature, so a signature alone says whether it is a contract. Class members are contracts unless `private` or `#`-named.
- **Names are scoped to a file, symbols to a directory.** A top-level name declared in more than one file of a directory is qualified by its file's stem, as in `button/render`, so neither hides the other. Overloads and accessor pairs within one file are variants of one symbol.
- **Imports resolve inside the tree only.** Relative paths, with TypeScript's `.js`-to-`.ts` mapping and index files; `paths` and `baseUrl` from the nearest `tsconfig.json` or `jsconfig.json`, following its `extends` and `references`; and packages in the tree by their `package.json` name, through `source`, `exports`, `module` or `main`, then an index or `src/index`. Imports and re-exports, including barrels, resolve to the declaring symbol. An `import.meta.glob` pattern resolves the same way, relative or through `paths` and the bundler's aliases, and is a dependency on every file it matches, less those a `!` pattern in its array leaves out. A Vue or Svelte template's component tags use the components they name, in PascalCase or, as Vue allows, in kebab case. Anything else, such as `node_modules`, is outside the repository.
- **What is skipped.** Declaration files (`.d.ts`), tests (`.test.`, `.spec.`, `__tests__`), minified files, and `node_modules`, `dist`, `build` and `coverage` directories.
- **Breaking changes** compare parameter types, optional and rest markers, and result types, ignoring parameter names; a parameter without a type compares as `_`. Constant values may change.

Python has a scanner of its own, built the same way:

- **The lexer** joins lines inside brackets and after a backslash into logical lines and records each one's indentation, which is how blocks are read. It knows prefixed and triple-quoted strings, and lexes an f-string's replacement fields as code.
- **Modules are directories**, `py`, like packages. A directory's `pyproject.toml`, `setup.py` or `setup.cfg` is its manifest; a directory with `__main__.py`, or a file that tests `__name__ == "__main__"`, is an entry point; a directory whose path has an `_`-prefixed part is private.
- **Contracts are public names**: those not starting with an underscore, plus special names such as `__init__`. `__all__` decides only what `from module import *` brings in. Signatures are the `def` and `class` lines without their colons, and `name: type = value` for module variables. A class's fields are the attributes its body assigns or annotates and those `__init__` assigns to `self`. A class with `Protocol` among its bases is an interface; every base becomes an embeds edge.
- **Definitions inside `if`, `try` and `with` blocks** are read as top level, since that is where conditional imports and definitions live. Imports at any depth are dependencies.
- **Imports resolve inside the tree only**: relative imports from the file's package, and absolute ones from the source roots, which are the repository root, `src`, and each project directory and its `src`. A directory a file adds to the import path at run time, with `sys.path.insert`, `sys.path.append` or `site.addsitedir`, is a source root too, when its path is a string or is built from `__file__` with `os.path` or `pathlib`; a plain string may be relative to the file's directory or the repository root, so both are tried, and a path computed any other way is ignored. A package found in no root but in exactly one place in the tree, as a vendored dependency is, resolves there. `a.b.c.name` walks packages and submodules to the symbol. As with JavaScript, a name defined in more than one file of a directory is qualified by its file's stem.
- **What is skipped.** Tests (`test_*.py`, `*_test.py`, `conftest.py`, `tests` directories), stubs (`.pyi`), virtual environments, caches, and `build` and `dist` directories.
- **Breaking changes** compare annotations, defaults, `*`, `**`, `/` and `*` markers and the return annotation, ignoring parameter names and a method's `self` or `cls`. Variable values may change.

C# has a scanner of its own, built the same way:

- **The lexer** knows regular, verbatim, interpolated and raw strings, `u8` literals, and verbatim identifiers such as `@class`. It keeps every branch of an `#if` group when each branch holds whole declarations, and only the first branch otherwise, so a method or class header split by `#if` reads as one declaration. The same member in two kept branches is a variant.
- **Modules are directories**, `cs`. Each `.cs` file belongs to the nearest `.csproj` above it, read with `encoding/xml`; MSBuild is not evaluated. A project is a test project, and skipped, when it or its nearest `Directory.Build.props` references a test framework or sets `IsTestProject`, or when its name ends in `.Tests` and the like; a conditioned signal does not count. The directory of a `.csproj` has it as its manifest, and its `AssemblyName` or file name as its name. A directory with `static Main` or top-level statements, in an executable project that no other project references, is an entry point. Files with no `.csproj` form one implicit project.
- **Names** carry parameter types, as in `Order.Add(Line,int)`, so overloads are separate symbols. Each type in a parameter list keeps only its last segment, uses the C# keyword for a .NET type such as `String`, and numbers type parameters by position: `Result<>.Map<>(Func<T0,M0>)`. A constructor is named after its type, an indexer is `this[int]`, an operator uses its .NET name such as `op_Addition`, and top-level statements are one `<Program>` function. Static constructors, finalizers and explicit interface implementations are not symbols; their code belongs to the type. The parts of a partial type are one symbol in the module of its first part by path; each member keeps its own file.
- **Signatures** are the declaration without attributes, comments or bodies, on one line, starting with the visibility. Properties keep their accessors, as in `{ get; private set; }`, and an enum member its value, computed when the source leaves it out.
- **Every member is a symbol.** Properties, events, fields, constants and enum members are kind `value`; no C# symbol has fields, so `find --kind field` finds no C# member.
- **Contracts** are symbols that other directories of the project can use: `internal` or wider, through every enclosing type. A module is private when nothing in it is usable from another assembly.
- **References resolve** through the namespaces a file declares, its `using` directives and the project's global usings, limited to the projects the file's project references. `using X = …` and `using static …` record an import; a plain `using` records nothing by itself. A call picks the overload that accepts its argument count; when none or several do, the edge goes to the type.
- **What is skipped.** Test projects, generated files (`*.g.cs`, `*.Designer.cs`, `// <auto-generated>`), `bin` and `obj`, and files that do not parse, which the extractor lists instead of failing.
- **Breaking changes** compare visibility, `static`, `abstract`, `virtual` and `sealed`, the types and default values, ignoring parameter names. A property may gain accessors but not lose one or narrow it; `set` and `init` differ; added `required` breaks. A type may gain bases and lose `abstract` or `sealed`; an interface may not gain a base. A `const` or enum value may not change; a field's initializer may.
- **Designs** must use the code's type parameter names: a design line `class Result<TValue>` against code `class Result<T>` reports "designed X, built Y".
- **Short targets** match a name without its parameter list or generic markers, so `Order.Add` finds `Order.Add(Line,int)`. A member of a nested type needs its full parent, as `Order.Line.Total`; an indexer needs its parameters, as `Order.this[int]`; top-level statements are `<Program>`.
- **Limits and gaps.** A renamed type parameter of a generic type is breaking on every member that uses it, since the comparison sees only the member. Names qualified by a file stem do not survive a dump round trip. A new abstract member on a public abstract class, and a new `required` member, are not reported; a new interface member with a default body is reported as breaking although it is not. A new enum member before members whose values follow a non-literal value is not reported. A wider method visibility, an added `virtual` and an added `params` are reported as breaking.

The same scanner reads AutoPen declaration lines, so design signatures and code signatures are compared by one piece of code. The tool is pure Go with no cgo: it cross-compiles, and `go install` needs no C toolchain. On this repository, the Go scanner produced the same modules, symbols, signatures and fields as a tree-sitter-based extractor it replaced, in about a twentieth of the time.

&#91;embedded content: tool architecture · core, ports and adapters\]

A run moves through these steps in order:

1. The VersionControl adapter materializes the base and head trees.
2. The SourceExtractor builds a graph for each tree: modules, symbols, signatures and reference edges. Each language's extractor reads the whole tree and their graphs are merged. Sub-trees with their own `go.mod` are part of the tree; each resolves imports through its own module path.
3. The config assigns each module a layer; modules that match no glob become Unclassified.
4. The domain classifies each symbol's change kind by comparing base and head signatures.
5. The domain checks layer rules and computes stability metrics on both graphs.
6. The application ranks the review queue and writes the map, report and slices through the Output port.

## Graph data model

One graph per tree, with three node kinds and two edge kinds; everything else is derived. The graph lives only in memory and is never written to a file. The renderer, the check report and the agent slices all read the same in-memory graph in the run that built it.

| Entity | Key fields | Notes |
| --- | --- | --- |
| Module | `id`, `path`, `name`, `layer`, `side`, `boundary`, `public`, `ambiguous`, `star`, `spoke`, `core_entry`, `files[]` | `name` is what the language calls it, such as the Go package name; `side` is `driving` or `driven` for hexagonal adapters, empty otherwise; `boundary` names the boundary holding the module; `public` marks a boundary's public packages; `ambiguous` lists the boundaries that tie for a module, which is then in none; in snowflake, `layer` is `contracts`, `assembler`, `engine`, `leaf` or `unclassified`, `star` is the star's directory, `spoke` the leaf's directory, for leaves, and `core_entry` the contracts or orchestrators entry that claims a core package |
| Symbol | `id` (module-qualified name), `module`, `file`, `line`, `kind`, `contract`, `signature`, `variants[]` | `kind` is function, method, interface, type or value; each variant is another declaration's file, line, signature and fields |
| File | `path`, `module`, `symbols[]` | Only needed for the inspector and diff attribution |
| Reference edge | `from`, `to`, `kind`, `file`, `line` | `kind` is call, type-use, implements or embeds |
| Containment edge | `module`, `symbol` | Implicit in `Symbol.module`; stored only in the rendered form |

A diff result, also held in memory, pairs two graphs and adds, per symbol, `change` (a change kind) and `before_signature`, plus the review findings that apply to it. Per module it adds before and after values for afferent coupling, efferent coupling, instability, abstractness and distance, and, for a language whose tests Treaty can find, contracts with examples, examples, errors proven, undeclared errors and errors declared but not returned; each contract carries its examples and its declared, returned and tested errors (see `scoring.md`). Per module edge it adds `new`, `violation` and the underlying references.

Symbol ids must be stable across renames of unrelated code, since agent slices and design files name symbols by id. Use `<language>:<module path>:<qualified name>`, such as `go:injection:Container.Resolve`, `go:internal/graph:Graph.Order` or `c:include/injection.h:inj_resolve`, and never a line number. The module path, not the package name, keeps ids unique when two packages share a name. Each module also records its `language`.

Each function also carries a hash of its normalized body. It is not part of any id or reference; it only tells an implementation-only change from an unchanged symbol.

## Diagram language (AutoPen)

AutoPen is the language of the graph. For code it exists only in memory: the extractors build it, the scoring reads it, the renderer draws it, and the run ends without writing it anywhere. It is structure only. Change kinds, metrics and findings are computed on demand and kept in memory beside the graph, never inside it.

The only AutoPen text on disk is design files. A person writes one to sketch a feature before the code exists, and the tool checks it against the code as it is built. So the text syntax is shaped for writing by hand, not for generated output or git diffs. Rough edges are expected and will be fixed as the language gets used.

**What AutoPen must express.** Modules with path and language; contract symbols with kind and signature; dependencies between modules and symbols; design elements that have no code yet; expectations, such as a maximum instability; and forbidden dependencies. Layers and adapter sides are not written in AutoPen. They always come from `treaty.yaml`.

**Decisions.**

| Decision | Choice | Why |
| --- | --- | --- |
| Base syntax | Paths as headers, each language's own declarations beneath, scoped by indentation | Code reads the way it is written, and nesting shows ownership. A small hand-written parser needs no dependencies. |
| Signature notation | Each language's own syntax, without bodies or receivers | A neutral notation loses information, and breaking-change rules are per language anyway. Receivers are detail below the level of a contract map. |
| Design and generated content | Only design files exist on disk | Generated AutoPen never leaves memory. A design names existing code by symbol id, resolved against the freshly built graph on every run. |
| References | Symbol ids only | Every graph is built from the tree it describes, so nothing can go stale. |
| Expectations | A small fixed set of `@` directives | Every check is already a short, closed list. An expression language would add an evaluator to the core. |

**Shape.**

- The first line is `autopen 1`. A design's second line is `design "<title>"`.
- Scope comes from indentation: exactly two spaces per level, and tabs are an error.
- A line at column zero is a header: `<lang>:<path>`. A path ending in a source file extension names a file, such as `go:adapters/database/DB.go`. Any other path names a module, such as `go:injection`, for designs where no file has been chosen yet. A file's module is derived from it: for Go, its directory.
- An indented line is a declaration in the header's language, one per line, without a body. Nesting shows ownership: methods and fields sit under their type. In Go, a nested line starting with `func` is a method and any other nested line is a field.
- A line starting with `@` is a directive, not code. No supported language starts a declaration with `@`. TypeScript decorators are not part of a signature, so they never appear.
- `//` at the start of a line is a comment.
- AutoPen's parser reads only headers, indentation and directives. The text of each declaration goes to that language's snippet parser.

Whether a symbol is part of the contract comes from the native syntax: in Go, an exported name, and for a method, an exported method on an exported type. Symbol ids are unchanged, `<lang>:<module path>:<qualified name>`, so the method below is `go:adapters/database:MySQL.Create` whichever file it lives in.

**Directives.**

| Directive | Placed under | Meaning |
| --- | --- | --- |
| `@expect instability <= N` or `>= N` | header | Martin's I |
| `@expect abstractness >= N` or `<= N` | header | Martin's A |
| `@expect distance <= N` | header | Martin's D |
| `@depends <target>` | header, declaration | Intended dependency; checked against layer rules immediately, before any code exists |
| `@forbid <target>` | header, declaration | No dependency on the target; globs allowed |

**Examples.** A design, `.treaty/designs/scoped-lifetimes.pen`:

```
autopen 1
design "Scoped lifetimes"

go:injection
  type Container interface
    func Resolve(ctx context.Context, k Key) (any, error)
    func Scope() scope.Scope
  const Scoped Lifetime = 2

go:injection/scope/scope.go
  @forbid go:injection/ports
  @expect instability >= 0.50
  type Scope interface
    func Resolve(ctx context.Context, k injection.Key) (any, error)
    func Dispose() error
  func New(parent injection.Container) Scope
    @depends go:injection:Container
```

Structs carry fields and methods at the same level, and struct tags need no escaping:

```
go:adapters/database/DB.go
  type DB interface
    func Create(data DTO) bool
  type MySQL struct
    Addr string `json:"addr"`
    func Create(data DTO) bool
```

**Designing in AutoPen.** A design is partial. It lists only what it adds or pins down, and code it doesn't mention is ignored. Whether an element is new isn't written down; the tool works it out against the current graph. A file in a header is a hint: symbols are matched by id, so moving code between files never counts as drift.

**Starting a design.** `treaty design new <name> [--from <module or symbol>...]` writes `.treaty/designs/<name>.pen`. It contains the header, then for each `--from` target the file headers and contract declarations from today's code. Internal symbols, locations and edges are left out. With no `--from`, the file has only the header. The command refuses to overwrite an existing design.

The person then edits declarations, adds headers and declarations, and adds directives. Scaffolded lines left unedited stay in the design and pin those signatures: `design check` reports if the code drifts from them. Deleting a line drops that pin. The map is display-only for designs; it draws them with `treaty map --design` but never edits them.

**Signature comparison.** Each language's scanner also reads AutoPen declaration lines, using the same code that reads source, so a design signature and a built signature go through one parser. Signatures are compared by structure, ignoring parameter names: `func Dispose(ctx context.Context) error` matches `func Dispose(c context.Context) (err error)`. Receivers are never written. The graph still records whether a Go method has a pointer or value receiver, the contract diff still reports a change as breaking, and the inspector shows it.

**Checking a design.** The map draws design elements with a distinct outline next to the real code. `treaty design check` compares a design with the current code and reports:

- designed contracts not yet built;
- built contracts whose signatures differ from the design;
- expectations that fail;
- designed dependencies that break layer rules;
- designed modules that `treaty.yaml` leaves Unclassified.

The same design block becomes the brief for an agent implementing it.

**Printing the graph.** `treaty dump` prints the in-memory graph to stdout in the same syntax, with one file header per source file. It adds what a design leaves out:

- internal declarations;
- a trailing `@<line>` on each declaration, and `@ptr` on Go methods with pointer receivers;
- reference edges nested under their source as `@call`, `@type-use`, `@implements` or `@embeds` lines, each with a target id and a location: `@<line>`, or `@<file>:<line>` when the edge was found in another file, such as a build variant;
- `@variant <file>:<line>` under a symbol for each build variant, and for each repeat of a name the language allows more than once, such as Go's `init`;
- `@import <module> @<line>` under a file header for each import of another module in the repository.

Design files may not use these. Output is canonical: headers are sorted by path, declarations follow source order, and edges are sorted by kind, target and location. It exists for debugging and golden tests. Parsing it back must yield the same graph, which proves that the snippet parsers and the extractors share one model.

```
go:adapters/reflectx/name.go
  func TypeName(t reflect.Type) string @7

go:internal/graph/names.go
  func typeName(t reflect.Type) string @9
    @call go:adapters/reflectx:TypeName @11
```

## Mechanical scoring

Four checks run on every diff, and each one is reproducible from the two trees and the config alone. Same inputs, same numbers.

**1. Contract diff.** Compare base and head signatures from each language's extractor, not text. Each language supplies its own breaking-change rules. Go follows the rules of `apidiff`: removed exports, changed parameters or results, and new methods on exported interfaces are breaking; renamed parameters, added struct fields and changed constant values are compatible.

A removed exported symbol pairs with an added one, and becomes a single moved change, when exactly one candidate matches on either side: the same qualified name in a different module, or the same module and signature under a different name. The methods and fields of a moved type fold into the type's change when their signatures are unchanged. When a type's fields change, the change lists the field lines removed and added.

A symbol declared more than once in a module, in files built under different constraints such as Go build tags, is one symbol with variants. It keeps the first declaration's location and signature, its reference edges are the union of every variant's, each carrying its own file, and its body hash covers every variant, so a change to one platform's code alone still shows. Variants whose signatures or fields disagree are reported as a finding.

**2. Architecture rules.** A module depends on another when it references one of its symbols or imports it at all, so a blank import, a dot import, a package-level `var _ = …` and code that runs only in `init` all count. A module edge is a violation when it breaks a rule of the declared architecture, and each violation carries the rule it breaks in words. In every architecture, composition may depend on anything and any edge into composition is a violation. For the modular monolith, an edge between two boundaries that depend on each other, directly or through other boundaries, is also a cycle finding, unless the edge already breaks a rule. Violations and cycles fail the check by default. With a base, only new ones fail: a violation whose module edge already breaks the rules in the base, judged by the head's `treaty.yaml`, is **existing**. It is still reported, listed and drawn, ranks medium rather than high, and a note counts it, but it does not fail the check, so a team can adopt Treaty on code that already breaks its rules and stop the debt from growing. Existing is judged per module edge, the same way `changes` lists new violations: new references along an edge that already violated do not fail. Without a base every violation is new. Unclassified modules produce a warning, not a failure.

**3. Stability metrics.** Robert Martin's package metrics, computed at module level on both graphs, with afferent coupling Ca and efferent coupling Ce counted as distinct modules:

```latex
I = \frac{C_e}{C_a + C_e} \qquad A = \frac{\text{exported interfaces}}{\text{contract symbols}} \qquad D = \lvert A + I - 1 \rvert
```

The report flags a domain module whose instability rises, and an adapter that other modules depend on.

**4. Review ranking.** Each finding gets a severity from its kind, and the queue sorts by severity, then by blast radius (count of contracts that transitively depend on the symbol).

| Finding | Severity |
| --- | --- |
| Breaking contract change | High |
| Layer violation | High |
| Interface change that breaks implementers | Medium |
| New module or new contract symbols | Medium |
| Compatible contract change | Low |
| Implementation-only changes, grouped | Low |

Which findings fail the check and which only warn is set in the config.

## Visual design

The HTML mockup is the reference: three panels, with the review queue on the left, the hexagon map in the middle and the inspector on the right. The same page runs two ways. Served live, it loads the view from the server and redraws on every rebuild (see Live map and MCP server). Written by `treaty map`, it is a single self-contained HTML file with the view embedded and no server. Either way the view embeds the source span of each symbol it shows, so the inspector can display code without reaching the repository.

**Map.** The layout follows the architecture (see Architectures). For hexagonal, concentric flat-top hexagons: domain in the center, application around it, and adapters around that, with composition as a half ring around the left of the adapters. Driving adapters sit on the left of the adapter ring and driven adapters on the right, labelled inside its bottom edge. Composition sits beside the driving side because it is what starts the program; its half ring is drawn even when empty, so a module can be moved into it. For clean, composition shares the left of the outer ring, at its far left. For snowflake, the layout is radial and recursive. The root star, labelled with the repository's name, is centred on the map. Each star's core sits at its center as two nested hexagons: its contracts inside the inner one, and its assemblers and then its engines in the band between it and the outer one, from 12 o'clock clockwise in directory order; both are drawn with room for one module when empty, so a module can be dropped there. Its spokes sit on a ring around the core, sorted by directory: a leaf as a ring round its packages, a branch as a smaller star, its arm pointing away from the parent's core. The root's spokes fill a full circle; a branch's fill an arc of 240° facing outward, leaving the side toward its parent's core for its edges. There is no composition ring; unclassified modules, a star's unlisted own package, sit on the outer arc along the bottom. Allowed dependencies run straight, bundled into lanes per pair of regions, between a star's core and its own spokes or the next star's core; only a violation bows, away from the center of the lowest star around both ends, so a sideways dependency is an outward chord between arms. A contracts module carries a small inner dot, an assembler a double outline and an engine a dashed one. A star's region menu has *Zoom to this star* and no rename, since its directory names it. A module is labelled with its path; the repository root, whose path is `.`, is labelled with the name its language gives it, such as its Go package name. Each module is a hexagon inside its ring or region, holding one cell per file, spaced evenly around a ring in file-name order and leaving the middle empty; a module with one file has its cell in the middle. Every cell has the same size across the map, so a module with more files is larger. A cell's shade darkens with its symbol count relative to the most crowded file, and hovering it names the file and counts its symbols and contracts.

The border stays the module's contract surface at every zoom, and every symbol is drawn once. Each file's contracts sit on the stretch of border facing its cell, marked by a bracket just inside the border, so position ties a contract to its file without lines or color. Inside, each cell holds the file's internals, drawn as their kind (function, method, interface, type or value) once a cell is about 20 pixels across, so crowding shows as a dense cell; "Show internals" or a selection that touches them shows them before that. Pointing at a cell, a bracket or a contract lights up that file's cell, bracket and contracts together, and a selected symbol keeps its file lit; nothing stays lit otherwise. Planned contracts, which have no file yet, wait in the empty middle. Its contract symbols sit evenly spaced on the module's border, and internal symbols appear inside only when the "Show internals" toggle is on or a selection touches them.

**Encoding.** Nothing relies on color alone; every color has a paired shape or glyph.

| Channel | Encodes | Values |
| --- | --- | --- |
| Node shape and fill | Symbol kind | Hollow circle function, filled circle method, hollow square interface, filled square concrete type, filled triangle value |
| Color and glyph | Change kind | Grey unchanged; green with + added; amber with Δ compatible, ! breaking, → moved or \~ implementation only; dashed in the planned color for unimplemented. In signature diffs, removed text is red and added text green, as in git; the color-blind safe themes keep blue for added and orange for removed. Hollow shapes take the color on their outline, filled shapes in their fill; the glyph sits beside the icon |
| Module border | New module; composition; public API | Dashed blue; a double outline for composition; a bold outer outline for a boundary's public packages |
| Teal and dashed | Unimplemented: designed or planned, not yet built | Teal (`#0d9488` light, `#2dd4bf` dark) on the symbol or module outline, always with a dashed outline so the state doesn't rely on color. It turns blue with + once built |
| Module edge | Dependency | Width grows with reference count; blue when new; amber when changed: it gained or lost a reference, or the signature of a symbol one of its references points to changed. A change to code alone does not count |
| Dashed edge with hollow arrowhead | Implements or embeds | Drawn separately from solid "uses" edges; a module pair with both bows the two curves apart |
| Magenta edge with ! marker | Rule violation or boundary cycle | Always drawn, even with module edges hidden; its label and the inspector give the rule it breaks. An existing violation, one the base has too, is thinner with a hollow marker |

**Aggregation.** By default, edges are drawn between modules only. Selecting a symbol draws its symbol-level edges and labels, and dims everything unrelated. The mockup's hand-placed layout does not scale: at more than about 12 modules per ring, module positions and edge routing must be computed, with edges bundled along the gaps between rings.

**Groups.** Within each ring, a directory with two or more packages or sub-directories becomes a group: a hexagon drawn around them, nested as deep as the directories go. A directory with a single child is skipped, a package with sub-packages is a group whose center is the package itself, and a group that would hold a ring's entire contents is unwrapped onto the ring. Groups never change the rules: layer rules, metrics and slices stay per package. Selecting a group shows its own coupling, instability, abstractness and distance, measuring its modules as one: only dependencies across its edge count, and its abstractness pools its modules' top-level contracts. Its inspector lists the modules outside it that it uses and that use it. These measure the working tree only, with no before and after, since a group is the layout's, not the analysis's. The layout is computed bottom-up for the fully expanded tree, so collapsing a group never moves anything. A group collapses on its own when it is small on screen, showing its name and counts, and edges attach to it instead of the packages inside; double-clicking it or using *Go to* on something inside it expands it. Selecting never moves the view or expands a group: a selection hidden in a collapsed group lights that group, and the inspector says where the selection is and offers *Go to*.

**Themes.** Every color on the page is a named token, named for what it means rather than its hue: surfaces such as `bg`, `panel`, `ink` and the ring tones, and signals such as `added`, `removed`, `changed`, `violation`, `planned`, `selection`, `claude`, `accent` and the three severities. A theme is a JSON file that sets every token, with a `name`, a `base` of light or dark, and a `group`. Treaty ships 18, in three groups:

- **Standard:** Light and Dark, after VS Code's default Light Modern and Dark Modern: neutral surfaces, its text grays and focus blue, and its own meanings for signals (git's added green, modified amber, error red, warning yellow).
- **Accessibility:** High Contrast Light and Dark, and Color-blind Safe Light and Dark. Color blindness is treated as an accessibility need met by its own themes, not a switch on every theme.
- **Style:** Dawn and Dusk (muted, low-strain), Fjord (frosty blues), Vampire (purple with neon), Harvest (warm earth tones), Blossom (muted pinks), Great Wave (ink blue and sunset, after Hokusai), Gumdrop and Gumdrop Light (pastels), Neon Rain (deep navy with neon), Comic (flat primaries with black outlines), Midnight (near-black navy), DOS (dark) and DOS (light) (only the 16 text-mode colors, as a black or a white terminal), and Windows 3.x (button-face gray, navy highlights and a teal desktop, from the 16-color VGA palette).

Treaty writes its themes to `~/.treaty/themes/` every time a server starts, each with a warning that it is rewritten and any change to it will be lost at any time without warning; `.defaults.json` in that folder records which files are Treaty's, so any other `.json` file there is a person's own theme, listed under Yours, picked up automatically and never touched. A default that no longer ships is removed. The Theme menu, on the project tabs' ribbon, offers System, which follows the operating system between Light and Dark, and every theme by group; a theme file that cannot be read is reported in the header and left out. The legend shows colors as swatches of the live tokens, never by name.

A test holds every default theme to the map's meaning: the five signals stay at least 15 apart in CIEDE2000, the severities at least 12, text meets WCAG contrast (4.5, or 7 for high contrast) and selection labels stay readable. Removed, which shows only in signature diffs, must read as text and stay at least 15 apart from added. Every theme except the color-blind safe ones uses the conventional green for added and red for removed, so planned and Claude take other hues there. The color-blind safe themes also keep added, changed, violation and planned, and added and removed, at least 20 apart when simulated for protanopia, deuteranopia and tritanopia (Machado 2009); no set of five hues managed that, so in them selection glows in the ink color instead.

**Panels and drawers.** The map, the review queue and the inspector are panels, each a tab in a stack. Stacks sit in drawers on the left, right and bottom of the map, in the center with the map, or in floating windows above it; by default the queue is on the left and the inspector on the right. Dragging the divider between a drawer and the map resizes the drawer, and dragging between two stacks in a drawer shares its room between them. Dragging a tab moves its panel: dropped on a tab bar it goes among that bar's tabs where a line shows, which also reorders a stack's own tabs; dropped on a stack's middle it joins that stack; on the near half of a stack in a drawer it splits the drawer there; at the workspace's left, right or bottom edge it docks in that drawer; anywhere else it floats, and a floating window moves by its tab bar and resizes from its corner. The map stays in the center. The map's views, References, Files and Symbols, reorder the same way within their bar but cannot dock, and their order is kept with the layout. Every strip of tabs, the project tabs included, scrolls sideways once its tabs overflow it: the wheel scrolls it, an arrow over each end shows while there is more to see that way, dragging a tab near an end scrolls toward it, and the selected tab is kept in view. An empty drawer takes no room. *Reset layout* restores the default, keeping any coverage tabs in the center. The theme menu and *Reset layout* sit on the project tabs' ribbon, above every map, and act on the map shown; a static map, alone in its browser tab, keeps them in its own header. "Show internals" and "Follow Claude" are options of each map, at the end of its view bar.

**Region menu.** Right-clicking a region, away from its modules, opens its menu, on the maps drawn as regions: layered bands, boundaries, grid cells and islands. *Rename…* asks for a name at the pointer; *Restore the name* gives the region its own label back. A boundary, a column of vertical or an island of modular, has *Rename boundary…* instead, which renames it in `treaty.yaml` through its YAML tree, keeping its globs, its place and comments, so the checks and agents follow; a name of the map's own would contradict the one the file gives it. *Zoom to this region* fits it in view; *Put its moved modules back* forgets the positions of the modules moved inside it. Names are kept per repository and architecture, by the region's own label, and are only for the map: `treaty.yaml`, the rules, the checks and every agent tool keep the label. A static map offers only the zoom. Menus open on the first enabled item, move by arrow keys, Home and End, and close on Escape, Tab, a press elsewhere or scrolling.

**Preferences.** A person's theme and panel layout are kept in `~/.treaty/settings.json`, so they follow the person across repositories, sessions, browsers and ports. A theme picked in one project's tab applies at once to every other open project's map, through the browser's shared storage. The live page loads them when it opens and saves each change through the server, in batches, merging only the fields that changed; it sends nothing until the saved preferences have loaded, so the layout a page starts with never overwrites the saved one. The first time a person's browser meets a server with nothing saved, the choices already in that browser become the saved ones. The file is replaced atomically, so two servers saving at once never tear it. A static map, opened with no server, keeps its choices in the browser. New panels, such as the Tests tab, join the same system, so each person can put them where they like. Each map's own choices, "Show internals", "Follow Claude" and region names, are kept in the repository's `.treaty/map.json`, merged the same way; "Follow Claude" was once kept for every map, and a map without its own starts from that old choice.

**Tests and coverage.** The live map has a Tests tab, docked beside the inspector and the Code tab. With nothing selected it lists every test as a file tree: directories, each package's tests, and the subtests a run reported, each opening and closing. Selecting a symbol shows only the tests that use it or its members; a file, those that use its symbols or sit in its `_test` file; a module or group, those in it or using it. A test uses what it names and what the helpers in its own test package name, transitively, and a test named for a symbol, such as `TestService_Map`, targets it. Each row shows its outcome as a glyph and a color, passed, failed, skipped, running or queued, and a failed test opens its output. Run runs every test shown, and each row's ▶ runs that test, subtest, package or directory alone. Version 1 runs Go tests, the `Test`, `Fuzz` and `Example` functions of `_test.go` files, an example only when it has an `// Output:` comment, with `go test -json`: modules run whole share one `go test` per Go module, and named tests run one per package. Treaty instruments the code itself rather than using `-coverprofile`: it rewrites copies of the Go module's files with counters on the same lines and builds them in with `-overlay`, so the working tree is never touched, and each test reports the counters that rose while it ran, with its subtests. A test that ran alongside another, through `t.Parallel()`, is marked shared, since the counters cannot tell them apart. A run whose instrumented build fails runs again with `-coverprofile`, measuring lines only. Coverage is per line, from the blocks that ran, and every run's coverage of a file adds to the earlier runs' until the file changes, when it is dropped. A module's metrics and a contract's inspector add what runs reached under Tests run: reach, decision outcomes and boundaries (see `scoring.md`). The group's Run tests button runs what the Tests tab's Run does for that selection: the tests that use the contract, or the module's tests and those that use it. C# tests run the same way: xUnit, NUnit and MSTest methods of test projects, one `dotnet test` per test project, with the files of the project and every project it references instrumented through an MSBuild target, so the tree is never touched (see `scoring.md`). Python tests run with pytest in one process, the test functions and methods of `test_*.py` and `*_test.py` files, a parametrized test's cases as subtests, with a plugin that serves instrumented copies of the tree's files as they are imported. JavaScript and TypeScript tests, the `describe`, `it` and `test` calls of `.test.` and `.spec.` files and `__tests__` directories, run with the runner each package uses, Vitest, Jest or node:test, which is given instrumented copies of the tree's scripts in their place, and a `test.each` test's cases are its subtests.

**Coverage tabs.** Clicking a test's name in the Tests tab, a package's or directory's name, or one of the Tests run rows opens a new tab in the center, beside the map, titled *Coverage ·* and what was clicked, on the code those tests ran; a row's arrow still opens and closes it. Each opening makes a new tab, closed by its ×, and none is restored on reload. The tab shows, file by file, the functions and methods the tests reached and those of the contracts they use, even where nothing ran, with the lines between them folded. A line with probes reads by a glyph, a color and a count, so it never relies on color alone: ✓ every probe reached, ◐ some, ✗ none, and reached of total and the percentage on the right. Clicking a line with some reached lists each probe on it: whether its statements ran, each condition's and operand's outcomes, quoting the expression, and where values fell against each exported constant. A block's statements after an `if`, `for`, `switch`, `select` or nested block count as a block of their own, as Go's cover tool counts them, since the one before may return. It draws as a ring around an icon: a faint track and an arc from 12 o'clock clockwise, so half covered is the right half. Symbols carry the ring on every map view; the Tests tab rings the selected symbol, file or module, and lists the coverage of a file's symbols or a module's files. A type's coverage includes its methods. Code no run has covered has no ring. A static map has no Tests tab content, since nothing can run.

**Terms tab.** *Built Oct 14, 2026.* The live map has a Terms tab, named for a treaty's terms and titled treaty.yaml in its tooltip, docked with the inspector, holding the whole file in an editor with numbered lines. Save sends it through the same strict reading `treaty check` uses, so a file that would not load is refused, and the refusal shows with its line marked in the gutter; nothing is written. Save also refuses when the file no longer holds the text the editor started from, so it never discards a change made elsewhere, by an agent, a move on the map or another editor. The tab reads the file again after every rebuild; with unsaved edits it keeps them and says the file changed on disk, and Revert loads the file as it is. A saved file rebuilds the map at once, and the checks and agents follow it. The whole file is shown, rather than a form per key, so comments and layout stay the person's, and the tab works for every key, boundaries included. A static map shows no editor, since there is no server to write the file. Selecting a module, or a symbol or file in it, marks in the gutter the line of each glob that places it, scrolls to the first, and says under the bar which glob under which key placed it; a module nothing places, or one claimed equally by boundaries, is said to be so. The module's inspector lists the same globs as *Placed by*. The globs come from the server; the tab finds their lines in the text as it stands, unsaved edits included. Under a previewed architecture no line places anything, so none is marked.

**The symbols view.** Besides references and files, the map has a symbols view that reveals what a caller can reach, the way code completion does after a dot. It starts at the repository's root, named by its package, such as a Go package name. A package opens to its subpackages and then its contract symbols, and a type opens to its members, each choice opening a column to its right. Packages code outside the repository cannot import are left out: Go internal and main packages, Python packages whose path has an `_`-prefixed part or that hold only scripts, JavaScript packages under a private `package.json`, and C# entry directories and directories with nothing another assembly can use. They return, with internals, when "Show internals" is on.

**Selecting files.** A file cell is selectable like a symbol or module. Selecting one keeps its cell, bracket and contracts lit, dims what it does not touch, and shows in the inspector its path, its symbol, contract and internal counts, the files and modules it uses and is used by, and chips for its contracts and internals. For agents, a file's selection id is its module's id and its path joined by `|`, with the module's slice.

**Manifests.** A package holding its language's module file, such as `go.mod`, `package.json`, `pyproject.toml` or a `.csproj`, is where a module begins. The file takes the first cell of the package's ring, at 12:00, ahead of the source files, and names itself instead of being shaded, since it declares nothing. Selecting it shows the file in the inspector.

**Changes since the baseline.** Against a baseline, a changed symbol's inspector shows its signature as a removed line and an added line, and its code as a line diff with the baseline, removed lines red and added lines green, for implementation changes as well as contract changes. What the baseline had and the working tree does not stays on the map in red with a dashed outline where it was: removed modules, removed files as cells of their module, removed symbols in those cells or their file's cell, removed module dependencies as dashed red arrows, and, when a symbol is selected, the references it lost. A removed symbol's inspector shows its old code, all red. A symbol that moved shows only where it went.

**Moving modules.** Pressing a module and holding still for half a second picks it up; moving first pans, as before. While it is carried, the band, ring or area under the pointer lights up, its edges fade, and the tip says what a drop will do; Escape puts it back. Dropped in its own band, ring or area, the module stays where it was put: the position is saved per repository and architecture in `.treaty/positions.json`, is honored only while it still lies in the module's band, and grows the module's groups to keep it inside. Dropped in another layer of a layered, hexagonal or clean architecture, including a side of the adapter ring or the composition arc, the server edits `treaty.yaml` through its YAML tree, keeping comments: it removes the module's exact path from every list and adds it to the target's, unless the wildcards already place it there. It then rebuilds, so the rules, checks and agents follow at once. In vertical and modular, a module dropped on another boundary gets its exact path in that boundary's globs, which beats every wildcard, and one dropped on shared or composition joins that list; its layer inside a boundary still comes from the layers' globs, so a drop on another cell of its own boundary is refused, and a move never creates a boundary. A shared or composition wildcard that still claims the module, since both come before boundaries, refuses the move with the reason. In snowflake, a spoke is its directory, so moves go by directory. A module at the top of its position, or a star's own package, dropped on the contracts or the band of assemblers and engines of its own star (an assembler, or with Shift an engine), the innermost star holding it, has its directory added to that list and taken out of the other; a star with no value gets a mapping, and a missing list is created as a flow list. A core package other than its star's own, dropped on its own spoke, is taken out of both lists. A star's own package never leaves its core; a package nested in a spoke, a drop on another star's core and a drop on another spoke are refused with the reason, the last with the advice to move the package's files; and a move never creates a star. Moves are refused while another architecture is previewed.

**Review queue.** Findings sorted as described under Mechanical scoring. Each item shows a severity icon, a title and one sentence, and selecting it selects the related symbol, module or edge on the map. Above them the queue says what `treaty check` would: what fails the check, as `fail_on` says, and what warns, as `warn_on` says, against the map's baseline. Each finding that counts toward either is tagged *fails the check* or *warns*. Tabs split the queue: All, first and the default, where each item is labelled with the tab it belongs to; New, what the change brings against the baseline; Existing, what the baseline already had; and Ignored, what `rules.ignore` ignores, with its reason. The chosen tab is kept in `.treaty/map.json`. Each item has *Ignore…*, which asks for a reason, or in Ignored *Stop ignoring*; an entry whose target is gone is listed in Ignored to remove.

*Ignoring decided Oct 15, 2026.* Items are ignored one by one, never by category, and only ignored ones are written down: everything else is recomputed from the baseline. An item is identified by its kind and target, readable in `treaty.yaml` and stable across edits, and carries a fingerprint of what it says, computed per kind from the data behind it and never from lines or wording. A changed fingerprint does not update itself: an item that changed since it was ignored goes back to New, counts as its kind again and is marked as ignored before, because the reason was given for what it said then. Treaty never rewrites the entry on its own; a person ignoring it again does. Breaking changes can be ignored too, since the fingerprint holds that one change, so a later break of the same symbol is a new item. Implementation-only changes, which gather many symbols, cannot. An entry whose target is gone is reported, while one whose target is still there but has no finding, such as an ignored breaking change after it merged, stays quietly. The fingerprints' definitions are part of the file format: changing one would un-ignore every entry of that kind, so it would need a new version. Build variants that disagree are one item per symbol, listing every disagreeing variant.

**Inspector.** Its content depends on the selection:

- **Symbol:** qualified name, kind, file, change kind, a line diff of the signature, and clickable dependency and caller chips.
- **Module:** files with change status, the five stability metrics before and after, the guidance for its layer, and its contract chips.
- **Module edge:** the rule, whether it passes, and each underlying reference with file and line.

Every inspector view ends with the agent context slice for that selection and a copy button, collapsed. It opens only when the person opens it and stays open until the selection changes; the choice is never saved. Selecting an arrow lists its references as a table of source, reference and destination, each row colored added, removed, or changed when the destination's signature changed since the base; clicking a source or destination selects that symbol. The page supports light and dark themes, keyboard selection of every node, and respects reduced-motion settings.

## Continuous integration

*Decided and built Oct 15, 2026.*

`treaty ci` checks a pull request in CI and shows the check on it; [ci.md](ci.md) is the setup. It compares with the merge base of HEAD and the target branch, as the live map's pull request baseline does, because comparing with the target's tip would blame the branch for whatever the target gained since. The target is the pull request's, from the service's environment, else the default branch, and a branch name is read as the remote's branch when the clone has it. A clone without the target, or too shallow to reach the merge base, fails with the command that fixes it rather than comparing with less.

Each finding carries the file and line it shows at, and a verdict, `fail` or `warn`, when it counts toward the failures or warnings as `fail_on` and `warn_on` say. A removed symbol shows at its old file without a line, since the base's line numbers do not hold, and a finding about a module at its first file. Only findings with a verdict are annotated: annotating every new contract would bury the few that need action. The report itself lists those first and folds the rest away.

The service is a driven port, Pipeline, found from the environment by the composition root. GitHub Actions gets workflow-command annotations, the Markdown report as the job summary, and the map's path as a step output. Bitbucket Pipelines gets a Code Insights report on the built commit with its annotations, sent through the proxy Pipelines provides, so no token is configured; the report is deleted before it is replaced, so an earlier build's annotations go with it. A PR comment was left out: it needs a token with write access, fails on pull requests from forks, and repeats what the summary and annotations show. Outside a service, `treaty ci` publishes nothing and prints the summary.

The repository's `action.yml` installs the release it is pinned to with `scripts/install.sh`, which checks the archive against the release's checksums, runs `treaty ci`, keeps the map as an artifact, and fails the job when the check fails. Treaty's own CI runs the action built from source on each pull request, so the action is tested with the code.

## Live map and MCP server

*Decided and built Sep 29, 2026.*

The map stops being a static page that has to be regenerated. A long-running server holds the graph in memory, watches the working tree, re-extracts it when files change, and pushes each update to every open browser with server-sent events. Each event carries the new version, baseline and any build error, and the page then fetches the view, which avoids a second protocol and needs nothing beyond the standard library. The server listens on 127.0.0.1 only, always on port 7878, so every session and browser finds it in the same place; it refuses requests addressed to any other host name, which blocks DNS rebinding, and it accepts writes only as JSON, which a web page on another origin cannot send without a preflight the server never grants. The same process serves the MCP tools, so the person in the browser and the agent in Claude Code always look at the same graph. One server runs per machine. It keeps a project for each repository a session works in. The server's one page, at its root, has a tab per open project, named for the folder, with its parent added when two open folders share a name; `/?p=<folder>` opens with that project's tab shown, which is the link sessions hand out. Each tab shows its project's map, served at `/p/<folder>/`, in a frame that loads the first time the tab is shown and stays loaded while the project is open, so switching back keeps the view. The tabs follow projects as sessions open and close them. They sit in the order their projects opened until the person drags them into another order, shown by the same insertion line as the map's tabs; the browser remembers it, and a project opened later goes last. Project tabs reorder but never dock. A project that opens later is marked until it is shown, and a hidden project whose agent points at something is marked in Claude's color. A project's map opened on its own moves into the page, so one browser tab holds every project.

**Starting and stopping it.**

- **From a session.** Claude Code starts `treaty mcp` over stdio as an MCP server. That process is a shim. It opens an attach stream to the server, an HTTP upgrade that then carries the session's newline-delimited JSON-RPC in both directions, and relays the session over it. If no server answers, the shim starts one apart from itself (in its own process session, logging to `~/.treaty/daemon.log`). When several shims start one at once, the first to bind the port serves and the rest exit. The first session in a repository opens its project. Later sessions there join it, so a second Claude Code in the same folder adds no second map.
- **On its own.** *Built Oct 15, 2026.* A person runs `treaty open [<dir>]`, to review a pull request or explore a codebase with no agent involved. It starts the server when none runs and opens the project without a session; the project stays open until the person closes its tab. `treaty serve [--open]` does the same and closes the project again when interrupted, unless it was open already. Neither writes to the repository: opening a project never creates `treaty.yaml`, and every edit of the file is written only when its text would change, so a repository reviewed with Treaty shows nothing new in `git status`. The map's own state lives in `.treaty/`, which ignores itself.
- **The browser.** A process that starts the server, `treaty open` or an agent's shim, opens a browser on the map unless a page already shows the server's projects; `treaty open` does the same when the server runs but no page shows it. The server knows a page is open from its poll for the project list, every two seconds. A newly started server waits three seconds before deciding, since a page left open by the server it replaced reconnects in that time, so `treaty restart` opens no second window.
- **Tabs.** Each project's tab shows, left of its name, a brain while an agent session works in it through MCP and a blank page while none does, and then a close button on its right. Closing the tab closes the project; a project an agent works in cannot be closed, and closes when its last session ends, unless the person opened it too.
- **Lifetime.** The attach stream is how the server knows who is connected: when a shim exits, however it exits, its connection closes and its session leaves. A project closes 30 seconds after its last session leaves, unless the person opened it, and the server stops 30 seconds after its last project closes, so closing every tab stops it. The grace lets a session that reconnects keep its map.
- **Restarts.** The server stops when someone runs `treaty restart`, or when the `treaty` executable is replaced, as `go install` does. Each shim notices its stream close. It reconnects within 15 seconds, starting the new server if needed, sends again every request still unanswered, and sends `notifications/tools/list_changed` so the agent reads the tool list again. A request that waits longer than that is answered with an error telling the agent to try again or to reconnect with `/mcp`. The shim only relays bytes, so a shim from an older build keeps working with a newer server. The attach stream carries a protocol number; when a shim and a server disagree on it, the server refuses the shim, which stops that server and starts its own. The browser reopens its event stream until the restarted server has rebuilt the project. The baseline, selection and which violations the agent has been told about live in memory, so a restart resets them.

**Finding the map.** Claude Code does not show an MCP server's output to the person, only to its logs, so the link reaches them through the agent: the server's MCP instructions give the agent the URL, say whether the map is new or the one already running, and ask it to share the link in its first reply. The `overview` result starts with the link too, and `treaty url` prints it on demand.

Either way it writes nothing tracked, and its state disappears when it stops. The static `treaty map` output stays available for a one-off snapshot.

**Baseline.** Changes are always shown against a baseline, and the person can change the baseline from the map's header while the server runs, without restarting it. There are three modes:

- **HEAD**, the default, which shows uncommitted work.
- **Pull request**, for code review: the merge base of HEAD and the target branch, so that every commit on the branch counts, however many there are. The target defaults to the remote's default branch (`origin/HEAD`, else `origin/main`, `origin/master`, `main` or `master`), and the person can type another.
- **Ref**, any revision, such as `HEAD~3`.

The server re-resolves the baseline every two seconds, so a commit moves a HEAD baseline forward. Each baseline tree is extracted once and cached by commit.

**Watching.** The server fingerprints the path, size and modification time of every file outside hidden, vendor and dependency directories, plus `treaty.yaml` and the designs, and rebuilds when the fingerprint changes. How often it looks depends on the repository's size: twice a second for small and medium repositories, and once every five seconds for large ones, those with 20,000 files or more or whose walk takes 250 ms or longer, so watching never becomes the work. A failed build, such as a config that does not parse mid-edit, keeps the last good map and shows the error in the header.

**Architecture view.** A dropdown in the header switches the architecture the map draws. Choosing one other than `treaty.yaml`'s previews it: the map shows the code fitted to that architecture, exactly as `treaty init --architecture` would propose it, with that architecture's layout and violations. Checks and every agent tool keep following `treaty.yaml` during a preview. The preview replaces `treaty.yaml` with that proposal only when the person presses *Use this architecture*; a preview left alone never touches the file, and choosing `treaty.yaml`'s architecture again, or *Keep*, ends it. The previous `treaty.yaml` is overwritten, not kept: an architecture is chosen rarely, usually at the start of greenfield work, and git holds the old file.

**Selection and pointing.** The agent reads what the person has selected on the map with `selection`, so the person can click a module and say "work here." The agent can also ask the person to look at something with `show`, but it never takes the view from them:

- **An offer, not a move.** By default `show` does not move the view or change the selection. The item pulses in teal, and a notice in the corner of the map gives the agent's reason with *Go* and *Dismiss*. The view moves only when the person clicks *Go*. An unanswered notice fades after 20 seconds, and a new one replaces it rather than stacking.
- **Follow Claude.** A switch at the end of the map's view bar, off by default and kept per repository, lets `show` move the view, but only after the person has left the map alone for 4 seconds. While they are using it, a request is an offer as usual.
- **Rate limit.** The server accepts one `show` every 15 seconds. A request sooner is refused with how long to wait, so the agent learns to hold back; a session that follows another server forwards its requests there, so the limit covers every session.
- **Guidance.** The tool's description tells the agent to use it only when it needs the person's eyes on one specific thing, such as before asking about it or when something needs a decision, and never to narrate progress.

**Layout under change.** Modules may move as others are added or removed; positions are not frozen to a baseline. The view is anchored to the current selection instead. If a selected module sits in the lower left of the screen and a re-layout moves it, the view pans and zooms with it, so it stays where the person left it. With nothing selected, the view keeps its center and zoom.

**MCP tools.** Every tool answers from the in-memory graph, in compact AutoPen where possible, so an agent can orient itself cheaply:

| Tool | Answers |
| --- | --- |
| `overview` | The whole architecture in a few kilobytes: modules by layer, contract counts, module edges. The agent's first call, instead of exploring files |
| `find` | Symbols and struct fields by name or kind, with id, file, line and signature; a field shows its type's location |
| `slice` | The context for working on one symbol, file or module, as compact text by default (exists) |
| `source` | The numbered lines of a symbol, from its documentation, or of a file's range, so an agent reads only what a slice points to. A file or range of more than 120 lines that is most of its file gives the file's outline instead, unless the agent asks for all of it |
| `impact` | What depends on a symbol, transitively: its blast radius, before an edit |
| `allowed` | Whether one module may depend on another, before an import is added. Modules may be named by id, path or short name, or by a symbol or file in them; only a path that matches nothing is treated as a module not built yet |
| `changes` | What changed in the architecture since the baseline: contract changes, new and removed edges, new violations. The agent checks its own edits with this |
| `plan` | Writes unimplemented AutoPen: the contracts and dependencies the agent intends to build, in design syntax. It is validated like a design, so it reports layer problems and conflicts with existing code, and it is overlaid on the live map as unimplemented. As the code is written, each item turns into a built one, so the person can watch the plan being filled in. A plan is saved as a design file in `.treaty/designs/`, so it survives a restart, `design check` works on it, and the person can open and edit it |
| `plan_delete` | Deletes a plan from `.treaty/designs/`, under the same name rules as saving, and the live map stops drawing it. A missing plan or a name outside the designs is a tool error |
| `selection` | What the person has selected on the map |
| `show` | Asks the person to look at one symbol or module: it pulses and a notice offers to jump there. At most once every 15 seconds |
| `check`, `design_check` | As today (exist); `check` summarizes by default, with `format: json` for the full report |

Every tool that takes a target accepts an id, a file, or a short name that matches exactly one symbol, module or file: a qualified name, a method's own name, or the tail of an id or path. An ambiguous name is refused with its candidates, and an unknown one with near matches.

**Nudging.** The server tells the agent about violations without being asked. Every tool result ends with a warning listing each layer violation in the code that this session's agent has not been told about yet, such as one its last edit introduced, with the rule and the first offending reference, and asks it to fix the violation or explain it to the person. `overview`, `changes` and `check` list violations themselves, so they only mark them told. A violation that is fixed and later returns is news again.

## Agent context slice

A slice is the minimum an agent needs to work on one symbol or module without reading the rest of the codebase: the target's contract, its neighbors' contracts, and the layer rules it must not break. Implementations outside the target module are never included.

Example slice for `go:injection:Container.Resolve` in the fixture, as `treaty slice --format json` prints it. Against a baseline, `contract` also carries the change, such as `"change": "breaking"`:

```json
{
  "schema": "treaty/slice/v1",
  "task_scope": {
    "symbol": "go:injection:Container.Resolve",
    "file": "injection/container.go",
    "line": 15,
    "end_line": 15,
    "layer": "application",
    "kind": "method"
  },
  "contract": {
    "signature": "func Resolve(ctx context.Context, k Key) (any, error)"
  },
  "may_depend_on_layers": ["domain", "application"],
  "neighbors": [
    {"symbol": "go:injection:Key", "relation": "uses", "signature": "type Key struct", "file": "injection/container.go", "line": 9}
  ],
  "excluded": {"modules": 5, "symbols": 19}
}
```

Rules for building a slice:

- Neighbors are direct uses and direct callers only; the agent can request a wider slice explicitly.
- A neighbor in the same module includes its signature; one in another module includes its signature only if it is a contract symbol.
- `excluded` counts what was left out, so the agent knows the slice is partial rather than complete.
- A module slice lists the module's contract, its allowed layers, and which modules depend on it.
- A violation slice lists the rule broken and the offending references, so a fix can be verified by rerunning the check.

Slices are regenerated from the graph on each request and never edited by hand.

## Interfaces

The tool ships as a single binary, `treaty`, driven by a config file at the repository root. The one-shot commands below build the graph fresh on each call. The live server, which also serves MCP, is described in Live map and MCP server; `treaty serve` and `treaty mcp` start it when it is not running. Everything the tool writes goes under `.treaty/` at the repository root, which ignores itself.

| Command | Does | Output |
| --- | --- | --- |
| `treaty -C <dir> <command>` | Runs any command on the repository at `dir`, as `git -C` does, so an agent or `.mcp.json` elsewhere can use it | As the command |
| `treaty check [--base <ref>] [--format json\|text\|summary]` | Runs all four checks on the working tree, and on its diff from base when one is given. Its notes say when it compared nothing: no base, or a base that is the current commit with nothing changed | Report JSON on stdout, the text queue, or a summary of the verdict, notes, violations and breaking changes with counts of the rest; non-zero exit on failure |
| `treaty overview`, `find`, `impact`, `allowed`, `source` | The MCP tools of the same names, on the working tree | Text on stdout |
| `treaty map [--base <ref>] [--design <name>...]` | Builds, scores and renders the diff, with any designs overlaid | Self-contained HTML file in `.treaty/out/` |
| `treaty design new <name> [--from <target>...]` | Scaffolds a design from the current contracts of the given modules or symbols | `.treaty/designs/<name>.pen`; refuses to overwrite |
| `treaty design check <name>` | Compares a design in `.treaty/designs/` with the current code | Missing, differing, layer-breaking, unclassified and failing items, non-zero exit on failure |
| `treaty slice <target> [--format text\|json]` | Builds a context slice from the current tree. A file slice lists every declaration in the file and the symbols in other files it uses or is used by; a module slice lists its files; every entry has file:line | Text on stdout, one line per entry, or slice JSON |
| `treaty dump [--at <ref>]` | Prints the graph in AutoPen, for debugging and golden tests | AutoPen on stdout |
| `treaty open [<dir>] [--port <n>]` | Opens this directory's live map, or dir's, without an agent, until its tab is closed, starting the treaty server when none runs and a browser when no page shows it | The map's URL on stderr |
| `treaty serve [--port <n>] [--open]` | Opens this directory's live map until interrupted, starting the treaty server when none runs | The map at `http://127.0.0.1:7878/?p=<folder>` |
| `treaty mcp [--port <n>]` | Relays an agent session over MCP on stdio to the treaty server, starting it when none runs and rejoining it after a restart | MCP on stdio; the map URL on stderr |
| `treaty restart [--port <n>]` | Stops the treaty server; open sessions start a new one and rejoin | A note on stderr |
| `treaty url` | Prints the live map's address for this directory, or fails when its map is not open. In Claude Code, `! treaty url` shows it in the session | The URL |
| `treaty here [--force]` | Registers treaty as an MCP server of the repository, so Claude Code sessions started in it run `treaty mcp`. Creates `.mcp.json`, or adds to an existing one keeping every other entry, the key order and the indentation. A different `treaty` entry is left alone unless `--force` is given | `.mcp.json`, and the next steps |
| `treaty init [--architecture <name>]` | Proposes a config for the named architecture (`none` by default, which declares no architecture) from the shape of the import graph for a person to edit, and creates `.treaty/`. For vertical and modular, see Architectures. For hexagonal, clean and layered: programs (such as Go `main` packages) and modules nothing imports are composition; a module that imports nothing in the repository but is used goes innermost, or lowest; every other module sits one layer inside the deepest module importing it. So the proposal has no violations. A library module with no imports either way is left unclassified and listed in the draft. Directory names are hints: they replace the shape's answer only when that adds no violation, and they set an adapter's side, which otherwise comes from whether it implements a core interface (driven) or calls the application (driving) | `treaty.yaml` draft |

Config file, `treaty.yaml`, for the hexagonal architecture (see Architectures for the others):

```yaml
version: 1
layers:
  domain:      ["internal/graph/**", "internal/lifetime/**"]
  application: ["injection", "injection/scope/**", "injection/ports/**", "injection/errs/**"]
  adapter:
    driving:   ["adapters/codegen/**", "adapters/testkit/**"]
    driven:    ["adapters/reflectx/**", "adapters/slogx/**"]
rules:
  fail_on: [breaking_changes, layer_violation, unclassified]
```

**Versions.** `version` is the file's format, written by `treaty init` and when a preview is adopted. It changes only when a key changes meaning or goes away; a new optional key keeps it, and a Treaty too old to know that key names it as unknown and says a newer Treaty may know it. A version newer than the binary reads is refused before any key is checked, asking for an upgrade. A file without a version line is version 0, the format from before versions. It loads like version 1, and `check` and `overview` add a note asking for `version: 1`. The rule names from before, `breaking` and `cycle`, are errors that name `breaking_changes` and `dependency_cycles`: only a few repositories had written them, and they are fixed by hand. Version 1 was settled before any release wrote it, so the move from `slices` and `contexts` to `boundaries` kept the number. Every key, adapter side and `fail_on` or `warn_on` entry must be known, or loading fails with the line and the nearest known word: a silently ignored typo is how a check stops checking.

**Rules.** `fail_on` and `warn_on` take `breaking_changes`, `layer_violation`, `dependency_cycles`, `unclassified` and `ambiguous_boundaries`; a rule in both fails. Rule names are the config's own: the loader turns them into the kinds of finding reports use, so reports kept their kinds when the names changed. With a base, only what the change introduced counts, as for violations: a module the base already had unclassified or ambiguous neither fails nor warns.

Working directory, never tracked:

```
.treaty/
  .gitignore   # contains "*"; written by treaty init
  designs/     # design files
  out/         # rendered maps and reports
```

Because `.treaty/.gitignore` ignores the directory itself, the repository's own `.gitignore` never changes.

## Delivery plan

Three phases, ordered so that each one is useful on its own: layer checks and slices first, because they help agents immediately and need only the graph. The map comes last because it consumes everything else.

&#91;embedded content: delivery plan · 3 phases, 3 gates\]

No dates are set; a phase starts only after the previous gate passes. Build a fixture repository that reproduces the mockup's `smarty/injection` PR #142 in phase 1 and use it as the regression test for every later phase. It lives in `internal/adapters/language/golang/testdata`: `injection-base` is the tree before the PR and `injection` the tree after it, and the tests commit the first and diff the second against it.

## Acceptance criteria

Each criterion is checked by an automated test against the fixture repository unless it says otherwise.

**Architectures**

- [x] On the tool's own repository, the generic engine gives the same graph and check output as the hexagonal-only engine it replaced.
- [x] Each architecture's config loads; an unknown architecture, an unknown clean layer, a boundary without globs and `boundaries:` for layered each fail with an error.
- [x] Vertical: an import from one boundary into another is a violation; shared code importing a boundary is a violation; inside a boundary, a lower layer importing a higher one is a violation.
- [x] Modular: an import of another boundary's internal package is a violation, and each edge of a cycle between boundaries is a cycle finding that fails the check.
- [x] Boundaries: the most specific glob wins, an exact path beats every wildcard, and boundaries that tie leave the module ambiguous.
- [x] `treaty init --architecture` proposes a config for every architecture; for hexagonal, clean and layered the proposal has no violations.
- [x] The layered, vertical and modular layouts place every module inside its band, cell or island with no overlaps.
- [x] Snowflake: placement looks through directories that hold no package, places a star's listed own package and every entry in contracts, assemblers or engines, exactly, a package beneath an entry that no entry names and an unlisted own package as unclassified, and every other position as a leaf.
- [x] Snowflake: every cell of the rule table is allowed or refused as decided, with the message naming the regions and what to do: sideways between spokes, not even on a branch's core and not even core to core; a spoke on any assembler; a spoke on an ancestor's engine, while it uses ancestor contracts directly; an engine past contracts and its star's engines; an assembler into a branch's spokes or past its ancestors' contracts; contracts using anything but the contracts of their star and its ancestors.
- [x] Snowflake: `orchestrators` loads as `assemblers` with a note, and with `assemblers` beside it fails to load.
- [x] Snowflake: every invalid `stars:` fails to load with an error naming the problem, the first version's shapes and `composition` among them; a misfit fails the working tree's check and is tolerated in the base; a `rules.ignore` entry for a broken dependency stops it failing until the dependency changes.
- [x] Snowflake: the layout places every contracts module inside its star's contracts ring, every assembler and engine in its band, every leaf module in its leaf ring; sibling spokes do not overlap, and every branch lies inside its parent's star.
- [x] Snowflake: `treaty init --architecture snowflake` on a graph shaped like agentportal-guard after its reorganisation proposes exactly that repository's stars, with its assemblers and engine, in a `treaty.yaml` that loads with no violations; on its tree before the move, it lists the 6 dependencies the move must fix; a package that uses two spokes but that a spoke uses stays a leaf.
- [x] Snowflake: the `allowed` tool names a spoke's structural implementation of a port in a core it does not import, through an alias.
- [x] Snowflake: a TypeScript, a Python and a C# tree are checked by the same rules as Go.
- [x] Snowflake: a Go test file, internal or external, importing a sibling spoke is a violation from a test, and none under `rules.tests: skip`; an import of a package under `_`, `.`, `vendor` or `testdata` is unclassified, naming its importer; a file under an unsatisfiable constraint is read and one under `//go:build ignore` is not; every `//go:linkname` is a violation naming its target; contracts that import the network, unsafe or a third-party module, or declare a variable that is not a sentinel error, are `impure_contracts`, ignorable one by one.

**Phase 1: Graph and layers**

- [x] `treaty check` on the fixture reports exactly one violation, `graph` to `reflectx`, with the reference `graph.typeName` to `reflectx.TypeName` and its file and line.
- [x] `treaty check` passes on the tool's own repository.
- [x] `treaty slice go:injection:Container.Resolve` returns the neighbors and exclusion counts shown in the slice example.
- [x] A module that matches no layer glob is reported as Unclassified, with a warning and exit code 0.

* [x] `treaty dump` on the fixture and on the tool's own repository, parsed back, yields an identical graph.
* [x] Two `treaty dump` runs on the fixture produce identical bytes.

**Phase 2: Contract diff**

- [x] The fixture diff classifies `Container` and `Container.Resolve` as breaking, `Lifetime` and `Binding` as compatible, and exactly four symbols as implementation only.
- [x] Instability for `graph` is reported as 0.33 before and 0.40 after, matching the mockup.
- [x] The review queue order matches a checked-in golden file.

**Phase 3: Map and agents**

- [ ] The generated HTML matches the mockup's panels, encodings and interactions for the fixture. Not yet compared by eye.
- [x] A synthetic graph of 50 modules and 2,000 contract symbols renders in under 2 seconds on a 2024 laptop with no overlapping module hexagons. The layout and HTML are tested; drawing it takes about half a second even in jsdom, checked by hand.
- [x] Every node, module and queue item is reachable and selectable by keyboard. Checked by hand in jsdom on the fixture and the synthetic graph: every module, symbol, file cell, group and queue item takes focus and selects on Enter.
- [x] The MCP server returns the same slice JSON as `treaty slice` for the same symbol.

* [x] `treaty design new probe --from go:injection` followed by `treaty design check probe` reports no findings, and a second `treaty design new probe` fails without touching the file.
* [x] Clicking a symbol in the map shows its code from the source embedded in the HTML file.

## Risks and open questions

The biggest risk and the biggest open question are the same: code the static graph cannot see. Raise each open question in the plan rather than resolving it silently.

**Risks**

| Risk | Effect | Mitigation |
| --- | --- | --- |
| Dependency injection, reflection and interface dispatch hide edges | Missing edges understate blast radius and hide violations | Treat `implements` edges as references; flag reflection call sites as unknown |
| Existing codebases follow no supported architecture cleanly | Most modules land in Unclassified and the map is noise | Six architectures to choose from; `treaty init` proposes a config for the chosen one from the import graph; Unclassified is a warning, not a failure |
| The live map re-lays out as modules appear | The person loses their place mid-session | Anchor the view to the current selection, and keep the center and zoom when nothing is selected |
| Layout degrades past about 12 modules per ring | Map becomes unreadable | Computed placement and edge bundling in phase 3, tested against the 50-module synthetic graph |
| The scanner sees syntax only | Method calls on values of unknown type (`c.g.Order()`) and implicit interface satisfaction must be inferred, so some edges are missed | Resolve names through each file's imports; resolve a method call only when exactly one method of that name is reachable; match method sets structurally for `implements` edges; never guess between candidates |
| A hand-written scanner misreads unusual syntax | Wrong signatures or missing symbols | Tests against deliberately awkward source (generics, raw strings, grouped declarations, comments); the dump round-trip test on the tool's own repository |

**Open questions**

- [x] Should version 1 add runtime traces from the test suite to recover edges hidden by dependency injection? No: edges hidden by dependency injection are out of scope.
- [ ] Is a module a package, or can one module span several packages through config?
- [x] Should breaking changes in internal packages count as breaking, given they cannot be imported from outside? Yes: they are marked absorbed when every dependent changed with them, rank medium, and still fail the check.
- [x] What is the diagram language's final name? AutoPen, formerly CML. Design files end in `.pen`; files saved as `.cml`, and documents that open with `cml 1`, still load.
- [x] Should the live server warn the agent unprompted when an edit introduces a violation? Yes: see Nudging.
- [x] Is polling the tree twice a second fast enough on large repositories? The rate adapts to size instead: twice a second for small and medium repositories, every five seconds for large ones (see Watching).
