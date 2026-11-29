# Per-user backup

`bongo backup user` writes one account (its keys, grants, group memberships and
every message blob) into a directory on the server, while the account stays
online. `bongo backup search` lists messages in such a backup. Restoring from a
backup is a separate command and is not part of this page yet; the format below
is designed for it.

## Commands

```
bongo backup user ADDRESS --to DIR
bongo backup search --from DIR --user ADDRESS [--subject S] [--sender S]
                    [--since DATE] [--until DATE] [--limit N] [--json]
```

Both talk to the node's control listener (`server.control_addr`, loopback only),
signed with `web.session_secret` exactly as `bongo user create` is. Pass
`--http-addr` and `--session-secret` (or `BONGO_WEB_SESSION_SECRET`) the same way.

* `DIR` is a path on the **server's** filesystem. It must be absolute and clean
  (no `..`), and may not be, or lie inside, `storage.data_dir`,
  `cluster.raft.data_dir` or `storage.pebble.wal_dir` (when set). Symlinks are
  resolved first, so a link into the data directory is refused. A missing
  directory is created with mode 0700; files are written with mode 0600.
* `DIR` itself must be owned by the user the server runs as and must not be
  writable by its group or by everyone (no `g+w` or `o+w`; 0700 or 0750 are
  fine). Otherwise another local user could plant a blob, a key file or a
  manifest that a later run, search or restore would read. `backup user` and
  `backup search` both refuse such a directory.
* Everything is written through a directory handle (`os.Root`), so a symlink
  placed inside the backup tree cannot lead outside it. The handle is checked to
  be the directory that was validated (same device and inode), so a path swapped
  for a symlink or another directory between the check and the open is refused.
  Temporary files get a random suffix and are created exclusively (`O_EXCL`), so a
  file or symlink planted at a guessed name is never written through.
* `ADDRESS` is the account's primary address or its user id.
* One backup runs at a time per node (a second request answers 409), and a lock
  file `.backup.lock` in `DIR` stops two runs sharing a directory. A lock left by
  a crashed run is never removed automatically: the error names the file.
* `search` finds the account from the manifests in `DIR`, never from the live
  store, so it works for an account that has since been deleted. It reads the
  newest complete backup and checks the key file against the manifest's SHA-256
  before it trusts the contents. `--since` and `--until` take RFC 3339 or
  `YYYY-MM-DD` (an `--until` date covers that whole day, UTC). Subject and sender
  are case-insensitive substrings. Results are newest first; the default limit is
  100 and the maximum 1000. A manifest in `DIR` that cannot be read, is damaged
  or names another user is skipped (logged with the user id of its directory
  and counted in `skipped_manifests` of the JSON answer), so one bad file does
  not stop searches of other accounts.
* Free space: a run refuses to start, and stops between blobs, when the
  filesystem of `DIR` or of the data directory is below the server's low-disk
  threshold (`storage.min_free_mb`, the same threshold that makes the server refuse
  new mail). It answers 507. A stopped run writes no manifest, so search and
  restore ignore it; the blobs it already copied stay and are reused by the next
  run. With `min_free_mb = 0` the check is off.

### Exit codes

| Command | 0 | non-zero |
| --- | --- | --- |
| `backup user` | the run finished with every blob copied or already present | any error, or the run finished but `blobs_missing` or `blobs_corrupt` is not zero (the manifest is still written, see below) |
| `backup search` | the search ran, including when the list was cut at `--limit` (then a notice `showing N of M matches` goes to **stderr**; stdout carries only rows) | any error: no backup, a refused directory, a key file that fails its digest |

## Consistency

The keys are read from a Pebble snapshot taken when the run starts, so every key
in one backup is from one moment and writes made during the run are not in it.
This was chosen over a Pebble checkpoint: a snapshot is O(1) and needs no
directory, where a checkpoint links or copies the whole server's files. The cost
is that while the run lasts Pebble keeps the files the snapshot can still see, so
compaction cannot reclaim them; a very long backup on a busy node holds extra
disk until it ends.

The backup reads this node's applied state and writes nothing to Pebble, the blob
store or Raft. A follower can lag the leader: run it on the leader for the latest
state. The manifest records `applied_index`, the Raft index applied when the
snapshot was taken, so the lag is visible.

The snapshot is closed as soon as the keys are read, before the first blob is
copied, so Pebble holds its files only for the scan, not for the blob copy.

Blobs are read from the live blob store after the snapshot. If a message was
expunged and the blob GC reclaimed its body in between, the blob is counted in
`blobs_missing`; the backup still completes. Every copied blob is hashed while it
is copied and refused (counted in `blobs_corrupt`, never stored) unless its
SHA-256 equals its name. The log carries the counts, not the hashes.

A run with `blobs_missing` or `blobs_corrupt` above zero still writes its key
file and manifest: everything else in it is good, and the counts say what is
not. Restore must treat such a run as partial: every message whose blob is not
in `DIR` is restored without a body (or skipped, with a report), never as if
it were whole, and it should tell the operator how many.

A blob already in `DIR` under its name is skipped as present only when its size
equals the server's copy; a file of another size is replaced. This is a cheap
check, not a hash check: **restore must hash every blob it reads** and refuse
one whose SHA-256 is not its name.

## What is in a backup

From the snapshot, for the account with id `{id}`:

| Content | Keys |
| --- | --- |
| The account's own records | everything under `/user/{id}/` except the three prefixes below |
| Address records | `/system/address/{address}` whose owner is the account |
| Aliases routing to the account | `/system/alias/{address}` whose target is its address |
| Grants given | `/acl/{calendar,mailbox,addressbook}/{id}/...` |
| Grants held | `/aclrev/u:{id}/...` and the forward `/acl/...` grant each names |
| Group memberships | `/system/groupmember/{id}/{group}` and `/system/group/{group}` |
| Blobs | every hash in a `MailMeta` `raw_message` and `attachments` (a split message's skeleton and its attachment blobs) |

The blob list uses `store.MailMetaBlobHashes`, the same function the blob GC uses
to decide what is referenced, so the two cannot drift.

### What is out, and why

* `/user/{id}/apppassword/` and `/user/{id}/devicelink/`: app password hashes and
  device-link tickets are credentials. After a restore the user creates new ones.
* Calendar credentials (`/user/{id}/calendar/{guid}`): the record is kept, but
  `publish_token` (the public feed link) and `publish_password_hash` are cleared
  and `published` is set false, and a subscription's `source_url` (which may hold
  a token in its path or query) is cut to its scheme and host, such as
  `https://feeds.example`. After a restore the owner publishes the calendar again
  (which makes a new link) and enters the feed URL of a subscription again; a
  restore must not fetch the cut URL as if it were the feed.
* The sealed password of each remote-fetch account (`/user/{id}/fetch/{guid}`):
  the record is kept with `credential` cleared, so a restored account shows
  "password needed". The fetched-message ledger (`fetchseen/`) is kept so that
  re-entering the password does not import everything again. `fetchstate/` is the
  worker's progress, bound to the account generation, and starts afresh.
* An address record under `/system/address/` that cannot be decoded is skipped
  and logged as a count (another account's damaged record does not stop the
  backup). If it is the account's own primary address record, the manifest's
  `records_skipped` counts it, and a restore has to recreate the record.
* DKIM keys, ACME keys, domain configuration, the domain-admin grants and the
  catch-all entries live under `/system/` and belong to the server or domain, not
  to a user.
* Grants the account reaches only through a group are the group's, not the
  account's. Group owners are not indexed, so a group the account owns but is not
  a member of is not found.
* Derived indexes (SQLite, Bleve) are rebuilt from the keys and blobs.

### Protect the files like the data directory

The profile is backed up whole. It holds the **bcrypt password hash**, the
**TOTP secret** and the hashed recovery codes. Anyone who can read a backup can
attack the password offline and can generate the account's second factor. The
backup also holds all the account's mail in clear. Keep the directory on storage
that is as well protected as `storage.data_dir`, on a filesystem owner the server
user controls, and encrypt it if it leaves the machine.

Logs (component `backup`) carry the user id, counts, the applied index and the
duration, never an address, folder name, subject, sender, key or blob hash. An
unexpected failure is logged by its class (for example `fs_open:no space left on
device`), not its text.

## Format (version 1)

The format names logical keys and content hashes only. It does not depend on how
the data directory lays out Pebble or blobs, so it survives a change to that
layout.

```
DIR/
  .backup.lock                       held while a run is writing
  blobs/{first 2 hex}/{sha256 hex}   one file per blob, shared by every user in DIR
  users/{user id}/
    keys-{UTC timestamp}.bkv         the records of one run
    manifest-{same timestamp}.json   written last; its presence marks the run complete
```

The timestamp is `20060102T150405.000000000Z` in UTC, so file names sort in time
order and a restore can choose a run by it. A key file with no manifest (a run
that crashed) is ignored. The directory is named by user id, not address, because
the address can change; the manifest records it.

Write order: blobs first (each through a temporary name, fsync and rename, so a
file with its final name is always whole and is never copied again), then the key
file the same way, then the manifest the same way. A second backup of an
unchanged account therefore copies no blobs and writes only a key file and a
manifest.

### Key file

The magic `BONGOBK1`, then records until end of file: `uvarint key length`,
`key`, `uvarint value length`, `value`. Keys are Pebble keys, values are the
stored bytes (protobuf for most records). Records are in a stable order. A reader
bounds the key at 4 KiB and the value at 64 MiB and treats anything else, or a
record cut short, as corruption.

### Manifest

```json
{
  "format_version": 1,
  "user_id": "...",
  "address": "alice@example.com",
  "created_at": "2026-11-29T15:04:05.123456789Z",
  "applied_index": 12345,
  "key_count": 20,
  "blob_count": 4,
  "blobs_copied": 4,
  "blobs_missing": 0,
  "blobs_corrupt": 0,
  "records_skipped": 0,
  "key_file": "keys-20261129T150405.123456789Z.bkv",
  "key_file_sha256": "..."
}
```

`blob_count` is the number of distinct blobs the account's messages reference;
`blobs_copied` is how many this run wrote (the rest were already in `DIR`).
`blobs_missing` and `blobs_corrupt` count blobs that are not in `DIR` for this
run, and `records_skipped` the account's own records that could not be read;
see Consistency for what restore does with them.
