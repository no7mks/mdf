# Initialize project files

Read the [project Reference](../references/project.md). Use its templates, declaration rules, and read-only checklist.

## Identify the target

1. On native Windows, tell the user to use WSL. Stop before writing.
2. If Git is missing, explain how to install it. Stop before writing.
3. In the target directory, run `git rev-parse --show-toplevel`. Use that root for this invocation.
   If the command fails, explain the error and how to select a Git worktree. Stop. Do not run `git init`.

A repository without commits is valid. Local setup needs no `gh`, remote, or network connection.

## Inspect without writing

Check each path component with `test -L` before access, including `.mdf` itself.
Inspect symlink chains without following them outside the worktree or into Git metadata.
Apply the safeguards below throughout setup.

1. Read existing instructions and maintenance guides. Inspect the code layout, Modules, scripts, and actual verification procedures.
2. Read CI definitions for context only. Do not assume PR CI exists. Never create, change, or take over CI/CD.
3. At the worktree root, inspect both the index and local edits.

   ```sh
   git status --porcelain --untracked-files=all
   git diff --cached --name-status
   git diff --name-status
   ```

4. Set `target_path` to each safe target in turn. Run `git check-ignore -- "$target_path"`.
   Exit 0 means Git ignores it. Exit 1 means no match.
   Investigate other errors before writing to that target.
5. Compare the declarations with the project evidence. Use the Agent assessment in the Reference.
   Only run a safe local project command if you need it to resolve an ambiguity and have authorization.
   Never publish or deploy.

## Explain the changes

Tell the user what you can reuse, what you plan to add, and which capabilities are missing.
Resolve factual questions from project evidence. Ask only about consequential ambiguities or conflicts.
An explicit request to run `$mdf init` permits local edits to the five project files.
For a read-only request, report the findings and stop. If the scope is unclear, confirm it before writing.

## Protect existing work

If you find a conflict, pause only the affected write and writes that depend on it. Preserve the current state.
Explain the conflict, its impact, and the decision you need. Resume according to the user's decision.

- For a dangling link, cycle, external destination, Git metadata target, or unclear destination, pause the affected write.
  Leave unrelated links alone.
- Reuse a safe internal link such as `AGENTS.md` pointing to `CLAUDE.md` for reading.
  Before writing through it, confirm that the user intends to change the destination. If uncertain, ask.
  Apply the same safeguards to the resolved path and the link. Preserve the link.
- If a path serves another purpose or has an incompatible configuration, pause that write.
  This includes legacy MDF formats. A different heading or an existing filename alone is no conflict.
- If Git ignores a target that needs changes, pause that write. Do not change `.gitignore`.
- If a target needs changes and has uncommitted work outside your own edits in this run, pause that write.
  Include staged, unstaged, untracked, deleted, and renamed files. Check both sides of renames.
  Even if local edits undo staged changes, protect both.
  Continue with unrelated changes or files that need no edits.
- If a project rule conflicts materially with a mandatory requirement, follow the `general` Guideline. Refer the conflict to the Owner.

## Write the project files

1. Immediately before each write, recheck the path, contents, and Git state.
   If anything changed, inspect it again. Reassess the write.
2. For a new file, confirm that the path is absent. Create it from the template without overwriting any existing entry.
   For an existing file, add only what it needs. Preserve customizations, comments, key order, and unknown keys on every run.
3. Use the project language for new human-readable text, including headings and template explanations. The default is `zh-CN`.
   Replace template prompts. Omit unused template sections. Keep project rules separate from built-in Guidelines.
   Unless explicitly requested, never copy user, parent directory, or session instructions into `AGENTS.md`.
4. Adapt each capability to the evidence. Keep working script paths.
   For an empty repository, use `missing` for all five capabilities. Describe each gap and its impact.
   Declare Modules only where the layout is clear. Otherwise, start with `modules: {}`.
5. Keep existing `.mdf/`, `docs/`, scripts, and historical materials in place. Link to existing guides.
   Do not migrate old assets, reconstruct past releases, or require a complete test suite.

Do not switch branches, stash, reset, or clean the worktree.

## Check and report

1. Apply the read-only checklist to the files you can safely inspect. Identify any checks you could not complete.
2. Repeat the Agent assessment separately. Within the safeguards, correct problems that your edits introduced. Recheck the result.
3. List the files you created, changed, reused, or paused. Explain each `missing` impact, `not_applicable` reason, and known command limitation.
4. Report that changes remain local. State that you did not write or restore the thin entry or version pointer.
   Stop before staging, committing, or delivering the changes.
