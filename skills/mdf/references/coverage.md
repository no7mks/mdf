# Coverage

Use Coverage to find risks in untested code. High Coverage alone cannot establish correct behavior.
Routine local verification needs no new full report.

## Coverage settings

The project sets its thresholds. Use the optional `coverage` mapping in either or both locations.

- In `.mdf/config.yaml`, put it at the top level for the Repo.
- In `.mdf/modules.yaml`, put it inside a Module entry for that Module alone.
  A Module needs no separate command or Repo threshold to set a threshold.
  Modules do not inherit Repo thresholds.

| Key under `coverage` | Scope |
| --- | --- |
| `ci_smoke` | Project CI `smoke` only. Exclude local `smart` and local `smoke`. |
| `release` | Regular releases only. Exclude Hotfixes. |

Each set is an independent mapping. Use `line` for minimum Line Coverage and `branch` for minimum Branch Coverage.
All these keys are optional. None has a default. An empty mapping sets no thresholds.
Use a finite number from 0 through 100 inclusive for each minimum. For example, `80` means 80% and `0.8` means 0.8%.
Reject strings, booleans and nulls as thresholds. Reject lists, scalars and nulls in place of mappings.
Preserve unknown keys. If one looks like a threshold, check its intent before judging results.

Example `.mdf/config.yaml` with sample percentages:

```yaml
capabilities:
  build:
    not_applicable: "The project ships scripts and has no separate build step."
  lint:
    command: make lint
  quick:
    command: ./tools/check.sh quick
  smoke:
    command: ./tools/check.sh smoke
  release:
    command: ./tools/check.sh release

coverage:
  ci_smoke:
    line: 70
  release:
    line: 80
    branch: 65
```

Example `.mdf/modules.yaml`:

```yaml
modules:
  api:
    paths: [services/api]
    coverage:
      ci_smoke: {line: 75, branch: 60}
      release: {line: 85.5}
  core:
    paths: [lib/core]
    coverage:
      release: {branch: 70}
  web:
    paths: [web]
```

Keep existing thresholds in tools, CI and project rules in effect. You need not copy them into YAML.
If the project explicitly applies a threshold to each Module, check each one.
For invalid or conflicting settings, report the file and key path or other source.
Investigate the discrepancy. If the intent remains unclear, ask the caller. Withhold the affected conclusion until you resolve it.

## Judge Coverage

Check collection and thresholds separately for CI `smoke` and regular releases.
Read the project instructions, scripts and CI definitions. YAML alone cannot establish whether the project can collect data.

| Project capability | Action |
| --- | --- |
| No collection capability | Disclose the gap. Do not require setup. If a threshold exists, investigate the conflict before judging it. |
| Collection available without thresholds | Collect and report the metrics. The values alone cannot cause failure. |
| Thresholds in effect | Compare each required metric with its minimum. If any falls short, do not report that gate as passed. |

Use the project's scope, calculation, rounding and comparison rules. Unless specified otherwise, a value meets its minimum at or above it.
Check Repo and Module results separately. Never offset a Module shortfall with a Repo total or other Modules' results.
Leave Modules without thresholds as they are.
Combine reports only as the project specifies. Never present a partial run as a Repo total.

For CI, use data from the actual `smoke` run and attempt for the required candidate.
Check for corrupt reports, missing metrics, impossible values and data from another candidate or cycle.
If expected collection fails or data is missing or invalid, disclose the problem even without a threshold.
Do not claim compliance or classify a collection failure as an absent capability.
For collection problems and unmet thresholds, follow [Handle failures](verification.md#handle-failures).
Never lower thresholds, remove settings or exclude code to obtain PASS.

## Regular release cycle

Meet each applicable threshold once in this release cycle. Resolve shortfalls before Consolidate.
Results from a previous cycle do not count. Without thresholds, collect available metrics for this cycle.

If a fix follows a qualifying measurement, identify the earlier candidate that produced it.
Do not attribute the measurement to the final candidate. Verify the functional impact of the fix.
MDF requires no second full Coverage run.

## Hotfix

In both modes, omit extra release measurements and regular release thresholds.
Keep `ci_smoke` and the project's own CI `smoke` thresholds in effect.
If the `release` command fails on a built-in threshold, retain the failure. Report the conflict instead of changing the command.
