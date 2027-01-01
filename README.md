# undocmd

**Ctrl+Z for files changed by an AI agent, or by any other command.**

[![CI](https://github.com/Richie11747/undocmd/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Richie11747/undocmd/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Richie11747/undocmd?include_prereleases)](https://github.com/Richie11747/undocmd/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Claude changed 40 things and now a test fails. Do you throw all of it away, or
search by hand? Neither:

```sh
undocmd fix npm test
```

<img src="docs/fix.svg" width="780" alt="undocmd fix runs the tests on copies of the project, finds the prompt that broke them, and narrows it down to one line in cart.py. Only that line is taken back.">

`undocmd fix` finds the prompt that broke it, and then the **smallest part** of
that prompt that is to blame. It takes back only that part. The rest of the prompt
stays, and so does everything after it, including your own edits. Before it changes
anything, it has **run your test on a copy** and seen it work.

And when everything has to go, `undocmd undo` is Ctrl+Z for the whole folder.
It does not matter *how* a file was changed: by an agent's edit tool, `sed`, a
script or `rm -rf`.

- **Everything is included:** uncommitted work, `.env`, files in `.gitignore`
  and `.git` itself.
- **No snapshot, no run.** If the snapshot cannot be completed, the command is
  not started.
- **Your own later edits are safe.** Undo reports a conflict instead of
  overwriting them, and `redo` reverses an undo or a fix.
- **Everything stays on your computer.** There is no account, server or
  telemetry, and no AI decides anything.

[Install](#install) ·
[Quick start](#quick-start) ·
[Claude Code](#claude-code) ·
[How fix works](#how-fix-works) ·
[Commands](#commands) ·
[How undo works](#how-undo-works) ·
[Limits](#limits) ·
[Storage](#storage-and-speed) ·
[Configuration](#configuration)

## Install

undocmd runs on macOS and Linux. On Windows, use it inside WSL. The current
version is a release candidate for v0.1.0.

**Homebrew**

```sh
brew install Richie11747/tap/undocmd
```

**Go 1.26 or newer**

```sh
go install github.com/Richie11747/undocmd/cmd/undocmd@latest
```

**Binary**, for `amd64` and `arm64`:

```sh
version=v0.1.0-rc.5
os=$(uname -s | tr A-Z a-z)
arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
file=undocmd_${os}_${arch}.tar.gz
base=https://github.com/Richie11747/undocmd/releases/download/$version
curl -fLO "$base/$file" -O "$base/checksums.txt"
grep " $file\$" checksums.txt | shasum -a 256 -c &&
  tar -xzf "$file" undocmd && sudo mv undocmd /usr/local/bin/
```

Newer versions are on the [releases page](https://github.com/Richie11747/undocmd/releases).
With the GitHub CLI you can also check that the file was built from this
repository: `gh attestation verify "$file" --repo Richie11747/undocmd`.

## Quick start

**With Claude Code**, set it up once and forget about it:

```sh
undocmd setup claude
```

From then on, every prompt that changes something can be taken back on its own:

```console
$ undocmd list
ID  WHEN        STATUS  CHANGES                        FOLDER      COMMAND OR PROMPT
3   2 min ago   done    1 added, 1 changed, 1 deleted  /home/me/x  claude: clean up the old scripts
2   9 min ago   done    3 added, 3 changed             /home/me/x  claude: add tests for the cart
1   14 min ago  done    12 changed                     /home/me/x  claude: rename sum to add everywhere
$ undocmd undo
```

**With any other agent or command**, put `undocmd run` in front of it:

```sh
undocmd run ./migrate.sh   # save the folder, run the command, record the changes
undocmd diff               # what was added, changed and deleted
undocmd undo               # back to the state before the run
undocmd fix npm test       # or take back only what broke this command
```

<img src="docs/demo.svg" width="670" alt="A cleanup script deletes .env and notes.md and changes cart.js. undocmd diff shows all three changes, and undocmd undo brings the files back.">

## Claude Code

Claude Code has its own `/rewind`. It is good at taking back what the edit tools
did, but [by its own documentation][rewind] it does not track files that only a
shell command changed, and usually not the edits of subagents. undocmd covers
both, because it looks at the folder and not at the tools.

| Can it bring back... | undocmd | `/rewind` | Git |
|---|---|---|---|
| changes by the agent's edit tools | yes | yes | to the last commit |
| changes by shell commands and scripts | yes | only in files Claude edited before | to the last commit |
| uncommitted work deleted by `rm` | yes | only files Claude edited before | only if staged or stashed |
| a deleted `.env` or other ignored file | yes | only files Claude edited before | no |
| only the lines that broke a test | yes | no | by hand |
| the conversation | no | yes | no |

How it behaves:

- The snapshot is taken right before the first tool that could change something.
  Questions cost nothing.
- After the answer, Claude Code shows what changed. To take it back without
  leaving Claude Code, type `! undocmd undo --yes`.
- With the next prompt, Claude is told what you took back, so it does not go on
  as if its changes were still there.
- After `undocmd fix`, Claude is also told which command its change broke.
- If the snapshot fails, the tool is not run and Claude says why.
- In a project with 20,000 small files, the snapshot took 0.3 to 0.7 s once per
  prompt, and every other tool call 7 to 20 ms.

`undocmd setup claude` adds hooks to `~/.claude/settings.json` and leaves the
rest of that file alone. `undocmd setup claude --remove` takes them out again.

Not covered: files outside the project folder, and sessions started in your home
folder, because the snapshots are stored there. Claude Code then shows a warning.

[rewind]: https://code.claude.com/docs/en/checkpointing#limitations

## How fix works

Any command will do that ends with exit code 0 when all is well: a test, a build,
a type check, or `undocmd fix "npm run lint && npm test"`.

1. **Find the run.** It tries the command on copies of earlier states, newest
   first, and halves the distance each time. With 50 prompts that usually takes about 10 tries.
2. **Take it out.** The changes of that run are removed from the project *as it is
   now*. Edits that came later are merged, line by line.
3. **Make it smaller.** It looks for fewer changes that are enough, in up to 24
   more tries. `--whole` skips this and takes back the whole run.
4. **Ask.** You see the lines and decide. `redo` reverses it.

What you can rely on:

- Your files are not touched until you agree. The copies are deleted afterwards.
- It does not make a test pass by throwing the test away. Tests that the run added
  stay, unless nothing else helps. Then it says so.
- If later work builds on the lines to blame, or two runs broke it, it says so and
  changes nothing.
- The history of Git stays as it is. The fix is a new, uncommitted change.

In a project with 20,000 files and 8 runs, all of this took 3 seconds, plus the
time of the command itself.

Good to know:

- "It works" means what your command means by it. If the test does not cover
  something, `fix` cannot know about it. The same goes for tests that fail now and
  then.
- The copies use your installed `node_modules`. Other
  [skipped folders](#skipped-folders) are missing there.
- A command that looks for files under the full path of the project, such as a
  Python package installed with `pip install -e`, sees your real files and not
  the copy.
- Your command really runs, several times. Do not use one that deploys something
  or changes a shared database.

## Commands

| Command | What it does |
|---|---|
| `undocmd run [--watch PATH]... [--] COMMAND` | Take a snapshot of the current folder, then run the command |
| `undocmd diff [ID] [--stat] [--file PATH]...` | Show what a run changed; `--stat` leaves out the lines |
| `undocmd undo [ID] [--dry-run] [--file PATH]... [--force] [--yes]` | Go back to the state before a run; `--yes` does not ask |
| `undocmd fix [--whole] [--dry-run] [--yes] COMMAND` | Find what broke a command and take back only that part |
| `undocmd redo [--yes]` | Reverse the last undo or fix |
| `undocmd list` | Show the history |
| `undocmd gc [--keep N]` | Delete old snapshots |
| `undocmd setup claude [--remove]` | Protect every prompt you give to Claude Code |

Without an ID, `diff` and `undo` use the last run in the current folder. Repeated
`undo` goes further back, one run at a time.

`undocmd run` returns the exit code of the command, or 128 + the signal number if
a signal ended it. It returns 125 when undocmd itself failed.

Pipes and shell built-ins need a shell: `undocmd run sh -c 'grep -l old * | xargs rm'`.

## How undo works

- It lists what will happen and asks first.
- If you edited a file **after** the run, undo reports a conflict and changes
  nothing at all. Pick other files with `--file`, or overwrite with `--force`.
- Commands that only look, such as `git status`, are not a conflict, even though
  Git rewrites its index.
- The current state is saved first, so `redo` brings it back, including edits
  overwritten with `--force`. Redo itself never overwrites newer edits.
- Files are prepared in full and then moved into place atomically.
- It never follows symlinks and never writes outside the watched folders.
- If undocmd is killed halfway, run the same command again to finish.

## Limits

**undocmd is not a backup.** A command has your permissions, so it could delete
`~/.undocmd` too.

It cannot undo:

- anything outside the watched folders, databases on a server, network requests
- sockets, pipes, devices and other disks mounted inside the folder
- the timestamp of a folder in which nothing else changed
- file owners, ACLs, extended attributes and hard links between your files

Also good to know:

- undocmd cannot tell who changed a file **during** the run. If you edit files
  while the agent works, undo takes those edits back too. It lists every file
  first, and `--file` picks only some.
- A program that keeps running in the background after the command ended can
  still change files. Undo then reports conflicts.
- If you use Git after a run that changed `.git`, undo may report conflicts
  inside `.git`.
- If undocmd was killed during a run, it cannot tell your later edits from those
  of the command. It says so before it asks.

### Skipped folders

By default, undocmd leaves out `node_modules`, `__pycache__`, `.cache` and the
caches of a few common tools. `undocmd run` lists the skipped paths every time.

Change that with a `.undocmdignore` at the top of the folder. It uses the syntax
of `.gitignore`:

```gitignore
# leave out
*.iso
# protect after all
!node_modules/
```

## Storage and speed

Snapshots live in `~/.undocmd` (or `$UNDOCMD_HOME`). On APFS, Btrfs and XFS they
use copy-on-write, so they take almost no extra space. Elsewhere, for example on
ext4, files are copied. Files that did not change since the previous snapshot of
the same folder are stored only once.

The first snapshot of a folder takes the longest. Measured several times on
GitHub's standard runners, whose speed varies, with 4 kB files:

| Files | Linux (ext4), first / next | macOS (APFS), first / next |
|---:|---:|---:|
| 10,000 | 0.4-0.9 s / 0.1 s | 2-3 s / 0.1 s |
| 100,000 | 4-9 s / 0.5 s | 17-41 s / 3-7 s |

Snapshots can contain passwords, just like your project does. They are not
encrypted, but only you can read them (folders 0700, files 0600). See
[SECURITY.md](SECURITY.md).

## Configuration

`~/.undocmd/config.json` is optional:

```json
{
  "keep": 20,
  "keep_prompts": 50,
  "watch": ["~/notes"],
  "ignore": ["*.iso"]
}
```

| Setting | Meaning | Default |
|---|---|---|
| `keep` | How many runs to keep | 20 |
| `keep_prompts` | How many prompts to an agent to keep | 50 |
| `watch` | Folders added to every run | none |
| `ignore` | Patterns to leave out in all folders | none |

## Development

```sh
go test ./...
```

The tests run the real binary in temporary folders only. CI runs them on ext4,
Btrfs, XFS and APFS, kills undocmd at every step of an undo, and fills up a disk.

Found a bug? [Open an issue](https://github.com/Richie11747/undocmd/issues) with
the output of `undocmd version`, your system and the steps that lead to it. For
security problems, see [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE)
