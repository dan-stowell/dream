# VM notes: the findings VM

This VM serves Dan's findings database at https://VMNAME.exe.xyz/: the
problems agents and people have found in code (security, billing,
correctness, performance, reliability), each with add-only evidence. Agents
on Dan's other VMs read and write it with the `findings` command through an
exe.dev VM-to-VM integration (https://VMNAME.int.exe.xyz); Dan uses the web
page. You're here to work on the app with Dan.

## The pieces

- `~/findings-app`: the app's source (Go, standard library only, with the page
  in `index.html`, embedded). This copy is the one that's live. Commit every
  working change here; the VM's hourly backups carry its history to Dan's
  control VM, spawn, which folds it back into the dream repo.
- `~/findings-db`: the data, a git repo of Markdown files, one directory per
  finding (`findings/F0001/finding.md` and `evidence/0001.md`, ...). The
  server commits every write with the writer as the author. **Never edit or
  commit in it by hand while the server is running**: the server keeps an
  in-memory index and is its only writer. To change data, use the API (or
  `findings`, which works here too through the integration). If a change
  can't be made through the API, add the API for it.
- The service: `findings.service`, running
  `~/.local/bin/findings-server -listen :8000 -db ~/findings-db`. Deploy a
  change with

      cd ~/findings-app && go build -o /tmp/fs . && install -m 0755 /tmp/fs ~/.local/bin/findings-server && sudo systemctl restart findings

  and check it with `journalctl -u findings -n 20` and a request. If Go isn't
  installed, install the current release from go.dev into /usr/local/go.
- `findings` (on PATH) is the command other VMs use; its source is in
  dream on spawn (`vm-findings`). If you change the API in a way the
  command should follow, tell Dan, and say what should change.

## How callers are identified

The exe.dev platform sets `X-Exedev-Source-Vm` on requests that come through
the VM-to-VM integration and strips it from every other path, and the private
HTTPS proxy sets `X-ExeDev-Email` for a signed-in person. The server trusts
only those, the VM header first. Keep it that way: no other way in, no
credentials of its own.

## Working

- Test against a scratch copy, not the live data: run a second server on
  another port with `-db` pointing at a copy (`git clone ~/findings-db
  /tmp/fdb-test`), with the headers set by hand (`curl -H 'X-ExeDev-Email:
  dan@buildbuddy.io' localhost:8001/...`). Deploy to the live service once it
  works.
- The page has to work on Dan's phone and in dark mode; check both widths.
- Keep the data format readable as plain Markdown, and keep evidence
  add-only. A change to the on-disk format needs a migration that runs
  through the server, and Dan's OK.
- The data holds real security findings: never send it, or parts of it, to
  outside services (CDNs are fine for the page's own libraries).
