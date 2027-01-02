# Project files and capabilities

## Project files

Keep these five files under the target worktree root. Distribute them with the project through Git.

| Path | Content | Template |
| --- | --- | --- |
| `AGENTS.md` | Team instructions, restrictions, and links to further reading | [Instructions](../assets/templates/AGENTS.md) |
| `PROJECT.md` | Prerequisites, constraints, verification, release precautions, and links to existing guides | [Project guide](../assets/templates/PROJECT.md) |
| `CHANGELOG.md` | Changes by version for readers | [Changelog](../assets/templates/CHANGELOG.md) |
| `.mdf/config.yaml` | Repo settings and capabilities | [Repo settings](../assets/templates/config.yaml) |
| `.mdf/modules.yaml` | Module names, paths, and optional details | [Modules](../assets/templates/modules.yaml) |

Keep existing team conventions and records. Template headings are suggestions.
For a new changelog, mark the starting point. Never invent past releases.
Do not create `CHANGE.md` for routine delivery. Leave any existing copy in place.
Keep shared installations and local output out of Git. If necessary, exclude runtime output through `.gitignore`.
Do not rewrite existing rules.

### Entry and version

The project also distributes a thin `SKILL.md` entry and a version pointer through Git.
Hosts discover `$mdf` through the entry. The pointer identifies one immutable version that authorized members can obtain.
Do not use a branch, `latest`, or a personal path as the target.
For each invocation, determine the version, settings, and working directory from the target worktree.
Never substitute a tool from another worktree, a previous session, or `PATH`.
This `init` procedure leaves the entry and pointer unchanged. It cannot create or restore them.

## Repo settings

Use a single YAML mapping in each configuration file. Preserve unknown keys, including those in Modules and capability declarations.

| Key in `.mdf/config.yaml` | Requirement |
| --- | --- |
| `language` | Optional nonblank string. The default is `zh-CN`. |
| `capabilities` | Required mapping with all five declarations below. |
| `coverage` | Optional [Coverage thresholds](coverage.md#coverage-settings). |
| `merge_managed_externally` | Optional boolean. The default is `true`. |

`true` leaves merges to IG, GitHub, or a person, and `false` lets MDF manage them.

| Capability | Purpose |
| --- | --- |
| `build` | Build the required artifacts. |
| `lint` | Check static rules. |
| `quick` | Detect regressions early in development. |
| `smoke` | Check for basic regressions before delivery. |
| `release` | Run the verification suite for a release. Never publish or deploy with this command. |

### Declarations

For each capability, use a mapping with exactly one of these keys. Give it a nonblank string value.

| Key | When to use it | Value and action |
| --- | --- | --- |
| `command` | The project has the capability. | Give the real shell command. During verification, use its actual result. |
| `missing` | The project has no such capability yet. | Describe the gap and its impact. Disclose both. Delivery can continue. |
| `not_applicable` | The capability does not apply to this scope. | Explain why. Do not repeatedly request it. |

Never count either placeholder as PASS.
If a command has known limitations, record them in a nonblank `limits` string alongside `command`.
Use the project language for `missing`, `not_applicable`, and `limits`.
Use an optional [budget](verification.md#command-budgets) only alongside `command`.

Reuse project scripts. Several capabilities can share a runner.
Start all commands at the target worktree root, including Module commands.
If a command needs another directory, include `cd` or a tool option such as `-C`.

## Modules

In `.mdf/modules.yaml`, use a mapping called `modules` with one entry per Module name.
If the layout is unclear or the project has no Modules, use `modules: {}`.
Use a mapping for each entry.

| Key | Requirement |
| --- | --- |
| `paths` | List one or more existing files or directories. |
| `capabilities` | Optionally declare any subset of the five capabilities in the same format as Repo declarations. |
| `coverage` | Optionally set [Coverage thresholds](coverage.md#coverage-settings) for this Module. |
| `depends_on` | Optionally list the names of other Modules. |
| `docs` | Optionally list paths to local documents. |

Use literal paths relative to the worktree root. Do not use globs.
Treat dependencies and documents as leads. Determine impact from the diff and actual dependencies.
If a Module has no separate command, normally omit that capability.
Use a Module placeholder only for a genuine local gap or a capability that does not apply there.

### Example

`.mdf/config.yaml`

```yaml
language: en
merge_managed_externally: true

capabilities:
  build:
    not_applicable: "The project ships scripts and has no separate build step."
  lint:
    command: make lint
  quick:
    command: ./tools/check.sh quick
  smoke:
    command: ./tools/check.sh smoke
    limits: "Covers api only."
  release:
    missing: "No release suite exists. A release has no release verification."
```

`.mdf/modules.yaml`

```yaml
modules:
  api:
    paths: [services/api]
    capabilities:
      quick:
        command: make -C services/api test-quick
    depends_on: [core]
    docs: [docs/api.md]
  core:
    paths: [lib/core, lib/shared]
```

### Select a capability for verification

For each relevant Module, apply the first matching rule.

1. If the Module declares a command, use it.
2. If the Module declares a placeholder, report it for that Module only.
3. If the Repo command applies to the Module, use it.
4. If the Repo command excludes the Module, look for an applicable check. If none exists, report the gap.
5. If the Repo declares a placeholder, disclose that status for the Module.

For Repo verification, use the Repo command and applicable commands from relevant Modules.
Even if the Repo declares a placeholder, run the available Module commands.
Report the status of the remaining scope. A result for one Module cannot establish PASS for another.

In the example, use the local `quick` command for `api` and the Repo `quick` command for `core`.
The Repo `smoke` command leaves a gap for `core`.

## Read-only checklist

Use this checklist before `mdf-check` is available. A dirty worktree is acceptable.
Use an available YAML parser or read the files manually. Do not install tools or change files.
Do not run project commands or judge the accuracy of documentation.

1. Confirm that all five project files exist.
2. Check that each YAML file contains one valid mapping document.
3. Check that Repo `capabilities` contains all five required keys.
4. Check every Repo and Module declaration. Require exactly one of `command`, `missing`, or `not_applicable` with a nonblank string.
   Reject nulls, bare scalars, and empty mappings. Allow `limits` only with `command` and a nonblank string.
   If present, check the [budget](verification.md#command-budgets).
5. If present, check that `language` is a nonblank string and `merge_managed_externally` is a boolean.
   If present, check the Repo [Coverage settings](coverage.md#coverage-settings).
6. Check the `modules` mapping and each entry against the Modules table.
   Require a nonempty `paths` list for each Module. Confirm that every listed path exists.
   If present, check each Module's [Coverage settings](coverage.md#coverage-settings).
7. Check each `depends_on` name against `modules`. Confirm that each document in `docs` exists.

Do not reject absent optional keys, unknown keys, dependency cycles, unassigned files, or incomplete dependencies.
Ignore links in Markdown prose. Check only the document references in `docs`.

Report each problem with its file and key path, for example, `.mdf/modules.yaml: modules.api.docs[0]`.
If you find no problems, report that the structure has no apparent errors.
This result cannot establish a verification PASS.

## Agent assessment

Compare declarations with project scripts, actual behavior, and the diff. Look for lost capabilities and commands that hide failures.

- Reject ambiguous commands such as `TODO` or `N/A`. Reject no-ops and false success such as `true`, `exit 0`, or `make test || true`.
  These examples are not a blacklist. Inspect unfamiliar commands before deciding.
- Keep the actual command even if it fails, breaks, or lacks a working environment.
  Never use a placeholder for a check that you skipped or did not select.
- If an existing check is difficult to integrate, find a way to invoke it.
  If you cannot determine how, pause that declaration. Ask the user for the invocation.
- If a placeholder conceals an existing capability, explain the loss.
  Within your authorization, restore the real declaration. Report the failure or environment problem to the Owner.
