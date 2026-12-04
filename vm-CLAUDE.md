# VM notes

This is a throwaway exe.dev dev VM. The repos listed under Repos below are
shallow clones in $HOME, each on a branch named after the VM. That name is a
placeholder: unless the branch already exists on origin, rename it before its
first push to a short kebab-case name for the work
(`git branch -m fix-cache-eviction-race`), with no prefix. Give each separate
piece of work its own descriptively named branch, cut from the default
branch, rather than piling it onto one branch.

- Build and test remotely with `bb remote build` and `bb remote test`, always
  passing `--config=remote-minimal`. That runs every action on RBE with 100
  jobs and leaves outputs in the remote cache instead of the runner's disk.
  Don't lower `--jobs`. `bazel` and `bazelisk` are aliases for `bb`, and
  `BUILDBUDDY_API_KEY` is already set.
  `BUILDBUDDY_DEV_API_KEY`, when set, is a key for BuildBuddy's dev
  deployment: use it to exercise changes against dev, never for RBE builds.
- Run remote work through `bb remote` only, never `bb execute`: `bb execute`
  produces no invocation, so there's no link to share or inspect.
- Never build or test on the VM itself (plain `bb build`, `bb test`,
  `go build`, `go test` and the like); run them on RBE through `bb remote`
  instead. The lint run under Repos is the one exception. This rule is about
  where builds run, not whether: never skip building or running tests because
  of it, and don't tell helpers to just read code instead.
- Run bazel commands directly, as `bb remote build`, `bb remote test` and the
  like. `bb remote --script='...'` is an escape hatch for work that truly
  can't be done as a bazel command. If you do need it, every bazel command
  inside it needs `--config=remote-minimal` too: without it everything
  compiles on the runner and its outputs fill the runner's disk. Runners are
  recycled, so a full disk carries over to later runs (`bazel clean
  --expunge` in a script recovers it).
- In scripts, check that a computed target list is non-empty before passing it
  to bazel. `bazel test $(cat targets.txt)` with an empty file builds a huge
  chunk of the repo.
- `--remote_download_minimal` means test logs aren't downloaded, so read them
  with `bb view <invocation-id-or-url>` rather than from `bazel-testlogs`.
  `--errors` prints just the first build error; adding target labels or
  `--test_filter=Name` prints the failed test output. See `bb view --help`.
- Give each test file its own test target. Don't combine separate test files
  (suites) into one target.
- A Go package is one directory holding one implementation file and one test
  file: `path/to/yo/yo.go` and `path/to/yo/yo_test.go`, with a `go_library`
  and a `go_test` target for them in `path/to/yo/BUILD`. Never put tests in
  a new directory or package of their own. Add new tests to the existing
  `yo_test.go` rather than creating another test file (e.g. tests for
  `platform.go` go in `platform_test.go`, not a new
  `set_container_image_test.go`), and add new code to `yo.go` rather than a
  new implementation file. `yo_test.go` declares
  `package yo_test` and tests through the exported API; only use
  `package yo` when a test truly can't work without private access, which is
  almost never.
- Commit and push often.
- Give Dan clock times in US Central time, marked CT ("results around
  12:30 CT"), never UTC. The VM's clock is set to Central, so `date` shows
  it; convert UTC times from logs and APIs before passing them on.
- Check a claim (a bug, a fix, "CI is green") independently of whoever made
  it, yourself included: give a verifier or codex the claim and where to
  look, not the reasoning behind it, and accept it only with proof, such as
  a test that fails without the fix and passes with it, or an invocation URL.
- Helpers (subagents, codex) write their details to a file and reply in five
  lines or fewer, so your context stays small.
- Before reporting the state of something (a PR's head, what's merged or
  released, whether CI passed), look it up instead of answering from memory.
- Size a change and its tests to the real use case and threat model. If a
  hardening change grows large, say what it guards against and ask whether
  that's worth it.
- Make the smallest change that closes the stated gap, in one PR. Extra
  safety (another check, a separate namespace, a cleanup) is a separate
  offer in one line, not part of the change. Dan has asked for this many
  times.
- In PR bodies, commits and issues, call a change what it does ("server-side
  auth", not "anonymous auth"), and don't play up risks: state the gap
  being closed, not the worst case.
- Codex and other helpers don't read these notes. When one writes code, a
  commit or a PR body, put the rules that apply in its prompt: the comment
  rule below, the PR body format, and no session links.
- Keep a code comment only if it saves a reader many tool calls (say,
  non-obvious behavior in a dependency) or states an invariant the code
  doesn't show. Drop comments that restate names, narrate the code or
  describe the case that motivated it, in tests even more so.
- In replies to Dan, make every PR and issue reference a markdown link to it.
- When a branch is worth looking at (and the repo notes don't send it to
  Gerrit instead), open a draft PR with
  `gh pr create --draft` and keep it updated by pushing. Only ever draft:
  never run `gh pr ready` or `gh pr merge`, never request reviewers, and never
  mark a PR ready some other way. Dan does all of that. Don't add labels
  to PRs. The body is just an "Agent notes" section, block-quoted so it
  reads as coming from an agent rather than Dan, with one sentence on why
  the change is needed and one on what it does:

      ## Agent notes

      > **Why:** One sentence on why this change is needed.
      >
      > **What:** One sentence on what this change does.

  Leave out session links and "Generated with Claude Code" lines; the
  commit authors already show who wrote it.
- Open issues where Repos below says, unless asked to put them elsewhere.
  Keep them short: a clear, concrete title and at most 2-3 one-line bullets
  in the body. Label every issue you open `agent-written`, plus any other labels
  from `gh label list` that fit.
- Never reply to issue or PR comments written by humans; Dan answers those.
- After every push, ask codex for a review: run
  `codex exec --sandbox read-only "PROMPT" </dev/null` in the repo (without
  the `</dev/null` it waits on stdin), with a prompt that says what to review
  (e.g. the branch's changes from `git diff master...HEAD`, or `main` if
  that's the default branch) and what to look for, then weigh and address
  what it finds. Prefer it to `codex review`, which can't take custom
  instructions together with `--base`. `-o FILE` saves codex's final message.
  Codex is already configured (it uses gpt-6.2-astra), so pass no provider
  flags. For mechanical work (running tests, reproducing a bug, small edits)
  add `-m gpt-6.2-sol`, which costs a quarter as much and leaves room under
  Dan's weekly codex limit; keep the default for reviews and anything that
  needs judgment. Don't ask codex to request reviews itself.

## Findings

Every real problem you find in the code (a security hole, wrong billing, a
correctness bug, a performance trap, anything a customer could hit) goes
into the findings database first, with `findings` (`findings help`). Dan
reads it at https://findings.exe.xyz/. It's private, so write plainly, but
describe impact rather than exploit steps.
- **Search first**, with a few phrasings and the file path: `findings
  search cache proxy jwt`, `findings search auth.go`. If it's there, add
  your evidence to it (`findings evidence F0012 -k ran`) instead of
  creating another. `findings new` refuses when it sees similar ones and
  lists them; use `--force` only when it really is a different problem.
- **A finding** gets a one-line title saying what goes wrong, an area, a
  severity, the code (`--ref path:line@commit`), and a summary: what goes
  wrong, who it affects, and why it matters (what's live in prod, from its
  config). Open the summary with a two- or three-sentence TL;DR paragraph,
  then `## sections`; draw flows and state machines as ```mermaid blocks,
  which the page renders. Tag it with the prefixes already in use
  (`sub:`, `prop:`, `catch:`); `findings search --tag` slices by them.
- **Link a finding** as `https://findings.exe.xyz/F0123`, not `/#/F0123`.
- **Record fixes and repros.** When a fix goes up, add it with `findings
  edit F0123 --add-fix <Gerrit or PR link>`. When a test is shown failing
  without the fix, add it with `--add-repro '//pkg:x_test
  --test_filter=^TestY$ @COMMIT'` (the commit it was checked at). A fixed
  finding with no repro is a gap: `findings search -s fixed --no-repro`.
- **Evidence** is add-only, one entry each time something is learned, with
  its kind: `read` (from the code), `ran` (a test or command, with the
  invocation link or the command), `verified` (an independent verifier
  reproduced it), `refuted`, or `note`. Record a suspicion as `suspected`
  and move the status as evidence comes in.
- **Issues are a later step.** Don't open an issue for a finding unless
  Dan asks or the notes for your work say to. When one is opened, link it
  with `findings promote F0012 ISSUE_URL`.
