# undocmd

Ctrl+Z for files changed by an AI agent, or by any other command.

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

**With any other command**, put `undocmd run` in front of it:

```sh
undocmd run ./migrate.sh   # snapshot the folder, run the command, record the changes
undocmd diff               # what was added, changed and deleted
undocmd undo               # back to the state before the run
```

undocmd saves the whole folder first, so it does not matter *how* a file was
changed: by an agent's edit tool, `sed`, a script or `rm -rf`. Uncommitted work,
`.env`, files in `.gitignore` and `.git` itself are included.

**No snapshot, no run.** If the snapshot cannot be completed, the command is not
started.

Everything stays on your computer. There is no account, server or telemetry.

## Install

undocmd runs on macOS and Linux. On Windows, use it inside WSL.

**Homebrew**

```sh
brew install Richie11747/tap/undocmd
```

**Binary.** Pick your system, `linux` or `darwin` (macOS), and your processor,
`amd64` or `arm64`:

```sh
file=undocmd_linux_amd64.tar.gz
base=https://github.com/Richie11747/undocmd/releases/download/VERSION
curl -fLO "$base/$file" -O "$base/checksums.txt"
grep " $file\$" checksums.txt | shasum -a 256 -c
tar -xzf "$file" undocmd && sudo mv undocmd /usr/local/bin/
```

The [releases page](https://github.com/Richie11747/undocmd/releases) lists the
versions. With the GitHub CLI you can also check that a file was built from this
repository: `gh attestation verify "$file" --repo Richie11747/undocmd`.

**Go 1.26 or newer**

```sh
go install github.com/Richie11747/undocmd/cmd/undocmd@latest
```

## Claude Code

Claude Code has its own `/rewind`. It is good at taking back what the edit tools
did, but [by its own documentation][rewind] it does not track files that only a
shell command changed, and usually not the edits of subagents. undocmd covers
both, because it looks at the folder and not at the tools.

- The snapshot is taken right before the first tool that could change something.
  Questions cost nothing. In a project with 20,000 small files, that took 0.3 to
  0.7 s once per prompt, and 7 to 20 ms for every other tool call.
- After the answer, Claude Code shows what changed. To take it back without
  leaving Claude Code, type `! undocmd undo --yes`.
- With the next prompt, Claude is told what you took back, so it does not go on
  as if its changes were still there.
- If the snapshot fails, the tool is not run and Claude says why.
- `undocmd setup claude` adds hooks to `~/.claude/settings.json` and leaves the
  rest of that file alone. `undocmd setup claude --remove` takes them out again.

Not covered: files outside the project folder, and sessions started in your home
folder, because the snapshots are stored there. Claude Code then shows a warning.

[rewind]: https://code.claude.com/docs/en/checkpointing#limitations

## Commands

| Command | What it does |
|---|---|
| `undocmd run [--watch PATH]... [--] COMMAND` | Take a snapshot of the current folder, then run the command |
| `undocmd diff [ID] [--stat] [--file PATH]...` | Show what a run changed; `--stat` leaves out the lines |
| `undocmd undo [ID] [--dry-run] [--file PATH]... [--force] [--yes]` | Go back to the state before a run; `--yes` does not ask |
| `undocmd redo [--yes]` | Reverse the last undo |
| `undocmd list` | Show the history |
| `undocmd gc [--keep N]` | Delete old snapshots |
| `undocmd setup claude [--remove]` | Protect every prompt you give to Claude Code |

Without an ID, `diff` and `undo` use the last run in the current folder. Repeated
`undo` goes further back, one run at a time.

`undocmd run` returns the exit code of the command, or 128 + the signal number if
a signal ended it. It returns 125 when undocmd itself failed.

## Undo is careful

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

## What is not protected

`undocmd run` lists skipped paths every time. By default these are
`node_modules`, `__pycache__`, `.cache` and the caches of a few common tools.

Change that with a `.undocmdignore` at the top of the folder. It uses the syntax
of `.gitignore`:

```gitignore
# leave out
*.iso
# protect after all
!node_modules/
```

undocmd cannot undo:

- anything outside the watched folders, databases on a server, network requests
- sockets, pipes, devices and other disks mounted inside the folder
- the timestamp of a folder in which nothing else changed
- file owners, ACLs, extended attributes and hard links between your files

Also good to know:

- undocmd cannot tell who changed a file **during** the run. If you edit files
  while the agent works, undo takes those edits back too. It lists every file
  first, and `--file` picks only some.
- A command has your permissions, so it could delete `~/.undocmd` too. **undocmd
  is not a backup.**
- A program that keeps running in the background after the command ended can
  still change files. Undo then reports conflicts.
- If you use Git after a run that changed `.git`, undo may report conflicts
  inside `.git`.
- If undocmd was killed during a run, it cannot tell your later edits from those
  of the command. It says so before it asks.

## Storage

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

Snapshots can contain passwords, just like your project does. Folders are
readable only by you (0700, files 0600). See [SECURITY.md](SECURITY.md).

The optional `~/.undocmd/config.json`:

```json
{
  "keep": 20,
  "keep_prompts": 50,
  "watch": ["~/notes"],
  "ignore": ["*.iso"]
}
```

`keep` is the number of runs to keep and `keep_prompts` that of prompts to an
agent. `watch` adds folders to every run, and `ignore` adds patterns for all
folders.

## Development

```sh
go test ./...
```

The tests run the real binary in temporary folders only. CI runs them on ext4,
Btrfs, XFS and APFS, kills undocmd at every step of an undo, and fills up a disk.

## License

[MIT](LICENSE)
