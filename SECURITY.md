# Security

## Reporting a problem

Please use **Security → Report a vulnerability** on the GitHub page of this
project instead of a public issue.

## What undocmd protects against

- **Other users on the computer.** Everything in `~/.undocmd` is readable only by
  you: folders are 0700 and files 0600. Original permissions are kept as
  metadata.
- **Symlink tricks.** Files are opened one path component at a time and links are
  never followed. A link planted by a command cannot make undo read or write
  outside the watched folders.
- **Leaks through output.** File contents are never logged. Only `undocmd diff`
  prints them, because that is its purpose. Control characters in file names are
  escaped.

## What it does not protect against

- **A hostile command.** The command runs with your permissions. It can delete or
  read `~/.undocmd`, or change files outside the watched folders. undocmd is a
  safety net for mistakes, not a sandbox.
- **The command given to `undocmd fix`.** It runs several times on copies in
  `~/.undocmd/trials`, which include files such as `.env`. The copies keep your
  project clean, but they are not a sandbox: the command can still use the network
  and write anywhere you can. The copies are deleted at the end, or by the next
  undocmd if this one was killed.
- **Secrets at rest.** Snapshots are not encrypted. A secret you delete from a
  project stays in old snapshots until they expire. `undocmd gc --keep 0` deletes
  all runs except those still running. The last undo is kept for `redo`; to
  delete everything, remove `~/.undocmd`.
- **Command lines and prompts.** The history stores the full command, including
  any password typed as an argument. With `undocmd setup claude` it also stores
  the first 200 characters of each prompt that changed something.
