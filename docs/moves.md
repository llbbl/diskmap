# Moving files

For moving folders to other storage: what is copied and checked, what gets deleted, and what to do if a run stops. Back to the
[README](../README.md).

## Move Cargo target folders

Move Cargo `target/` folders to an external drive and leave a symlink in their place:

```sh
diskmap rust-targets                        # list what would move from the home folder
diskmap rust-targets ./my-project           # list one project only
diskmap rust-targets --apply ./my-project   # move it
```

On Linux, read [Linux](linux.md) first. Flags go before paths. The destination is the one `rust_targets` folder set in the config. Its drive
must be mounted and have room for each folder plus 1 GiB. A destination that leads outside the drive's
`root`, through a symlink or another mount, is refused.

- A copy is named after its git repo plus the path inside it (`app`, `app-src-tauri`), or after its path
  below the home folder if it is in no repo. A short hash is added when another project has that name.
- A project is skipped if its `target` is listed in `scan.exclude` or contains something that is. The same goes for
  [protected](#protect-files-and-projects) paths.
- Each folder is copied and verified before the symlink is made. The original is removed only after
  the move is in both logs: `moves.jsonl` in `data_dir` and next to the config file. These must be two
  different files.
- If a move is interrupted, run the same command again to finish it, before you build. Until then the
  original is at `target.diskmap-old`. Whatever is left of it is compared with the copy again before it
  is removed. If they don't match, diskmap keeps both and you decide which one to delete.
- Unfinished copies are in `.diskmap-staging` inside `rust_targets`, each with an `owner.json` that names
  its move. diskmap discards only a copy that belongs to the move it is resuming. It stops at any other
  copy there and leaves it for you to check. It ignores `*.diskmap-partial` folders from earlier versions.
- If a build creates a new `target` during a move, diskmap stops and keeps both. Stop builds and
  editors that run cargo before you use `--apply`. diskmap compares the original with the copy just before
  it removes the original, but a program that still has a file open can write to it after that check, and
  that write is lost. Only size, modification time, mode and link targets are compared, not contents.
- `cargo clean` removes only the symlink, so the copy stays on the drive. After the next build, diskmap
  skips the project and names the earlier copy. Delete that copy yourself, then run again.

## Plan
Preview which unused user data could go to archive storage. This never moves, changes or removes your files:

```sh
diskmap plan               # the current index
diskmap plan --all         # also every folder that is left for you to decide
diskmap plan --save        # also write the plan to plans/plan-<timestamp>.json in data_dir
```

- Set where folders go with `[destinations.<name>.mirror]` in the config. The closest mirrored folder wins, and the path
  below it stays the same. A folder that contains another mirrored folder is left for you to decide.
- Only unused user data from the report whose last use is known is planned. Each folder is checked again on the disk, without
  opening a file. One that changed, now belongs to a project, holds something in `scan.exclude` or something
  [protected](#protect-files-and-projects), is partly in the cloud,
  or has something at its target already is listed for you to decide, with the reason. The
  exception is a folder that is at its target in full.
- If something is at the target, it is compared by names, sizes and times, never by contents. A folder that is there in full is
  listed as "Already at the destination, not verified". A run of the saved plan doesn't copy it, but
  [records it](#record-what-is-already-there). Otherwise you see how many files are there,
  differ or are new. That takes one lookup for each file, which can be slow on a network share. It proves no copy, so
  keep the originals. If diskmap made the copy itself, `diskmap moves` says whether it was verified.
- To copy such a folder anyway, set `"keep-both"` for its mirrored folder in `[destinations.<name>.taken]`. The folder then
  goes beside what is there, under a name like `Old (diskmap 2024-05-31)`, dated by its newest file, and the plan warns about it.
  Nothing there is replaced or merged, and diskmap never decides which side is newer. That takes the space twice. This is
  for whole folders only: loose files directly in a mirrored folder are still left for you to decide. A folder is left out of
  later plans while the record has a verified copy of the same contents and all its files are still there, unless it was
  [copied back](#copy-a-folder-back).
- A plan is only saved if each destination is connected, is the volume in `volume_uuid` if that is set, and keeps 1 GiB free.
  Destinations of the same total size are counted together, because they could share their space.
- If `[rules]` in the config has changed, run `diskmap classify` before you save a plan.
- A plan never replaces another one. If the filesystem of `data_dir` can't guarantee that, as with exFAT, saving fails.

`diskmap apply` copies what is in a saved plan. A copy only reads the originals, so it frees no space until you also
[remove them](#remove-the-originals):

```sh
diskmap apply <plan>                    # check it again and print the codes
diskmap apply <plan> --approve <code>   # copy, and keep the originals
diskmap apply <plan> --remove <code>    # delete the originals of what was copied
```

- The file is a selection: you can remove entries first, or add some from a newer plan of the same scan. Each entry must be
  exactly as in a plan made now, or the file is refused with the reason. The code is only good for the file as it is.
- With a [memory limit](getting-started.md#memory-limit), a plan is also refused if a folder in it has too many files for that. In the
  same way, a removal leaves such a folder as it is, and a copy back of it is refused. If an earlier run was interrupted, the check
  still prints a code, and a run with that finishes only what was interrupted.
- Each folder is checked once more right before its turn, copied to `.diskmap-staging` on the destination, read back and compared,
  and only then renamed to its target. Nothing at the destination is ever replaced, except on the kind of share below.
- Some network shares, such as SMB shares on macOS, can't rename without the risk of replacing something. A run tests that once
  on each network destination, in `.diskmap-staging`. There it makes an empty folder at the target, records it, and puts the
  copy in its place. An empty folder that someone else makes at that exact path in the instant before the rename is replaced; a
  folder with anything in it never is. Single files and folders with files that are hard links of each other aren't copied there,
  and the plan is refused with that reason. A share that doesn't say when a folder was made is refused too.
- If a run to such a share stops and leaves an empty folder at the target, the next run finishes with it if it is the recorded one.
  An empty folder that isn't recorded is never removed: the run names it, and you can remove it if it isn't yours. The checked
  copy stays in the staging folder meanwhile and isn't copied again.
- The first failure stops the run. So does Ctrl-C, which removes the unfinished copy. After that, or after a crash, run the same
  command again: it cleans up, leaves out what was copied before and copies the rest. After a power loss or if the drive was
  pulled out, it can stop instead. Then it names the staging folder and says what to check before you delete that by hand.
- A copy that was stopped while it was renamed is only finished if every file is still the one that was made, with the
  recorded name, kind, size and time, and if those still in the staging folder have the same content too. Permissions and
  extended attributes aren't compared again, and a `.DS_Store` can be missing, or new at the target, because of Finder.
  If anything else differs, the run stops, changes nothing and names what is left. Keep that until you know that an
  intact copy of each file exists, because you can have removed the originals since.
- What an interrupted run left in the staging folder is only removed by a run of the same plan file, once the originals have
  passed its check. That compares their names, kinds, sizes and times. Only if the copy there was already checked, `diskmap apply`
  also reads every original file of it, but not its extended attributes, with or without `--approve`. If one can't be read or
  has other content, the copy stays and nothing is copied.
- What another plan file left unfinished is finished if a part of it is at its target already, or else it stays, with a
  warning. It only stops a run that needs the same target.
- Folders that have to be made above a target are private to you. Names, times, links, hard links and extended attributes must
  arrive. Permissions and owners are kept if the destination allows it.

Saving a plan needs a scan made by this version or a later one, because older ones have no ID to tell them apart.
This version still reads and finishes the plans that the last one saved. An earlier diskmap can't read a plan with a folder to
[record](#record-what-is-already-there).

`diskmap moves` lists the copies made from a plan, the newest first, and how far each one got. `verified` means that the copy was
checked and diskmap left the original as it was, `removing` that a removal of the originals began, `done` that it finished, and `returned` that the folder was [copied back](#copy-a-folder-back). The
record is kept twice, as `moves.db` in `data_dir` and next to the config file, which must be different folders on file systems that
support locks. Moves of `rust-targets` are not in it. As soon as this version runs an approved plan or a removal, even one
that copies or removes nothing, an earlier diskmap refuses to use the record.

`diskmap audit [--full] [move ID]` compares the copies with that record and changes nothing. It looks at names, kinds, sizes, times
and link targets, and with `--full` it also reads every copied file, which can take as long as the copy did. The exit code is 1 if it
found a problem. A drive that isn't connected is listed as not checked, which alone still gives 0. Extended attributes, which include
resource forks on macOS, aren't in the record, so matching contents say nothing about them.

It also looks for the originals, but never reads them. It names those that are gone or changed and whose copy isn't as it was
recorded either. Originals that are still there after a finished removal, or can't be looked at, are a problem too, and so are those
that are gone before a removal while the drive with their copy isn't connected. If the copy is fine or its drive isn't connected,
originals that changed since the copy are only listed.


## Record what is already there
A folder that is already at its destination can be recorded as a copy after both sides are read, and its originals are removed
only by the usual [removal step](#remove-the-originals). `diskmap apply <plan> --approve <code>` does that after its copies:

- Every file is read in full on both sides. Names, contents, sizes and link targets must be equal, and times up to 2 seconds,
  also those of folders and links. What is at the destination is flushed to the drive and read back from there, and is never changed.
- With any difference, such as a file less or more or a name in another case, that folder isn't recorded. diskmap changes nothing
  on either side, the output says why, and the run goes on with the next one.
- `diskmap moves` marks it as `adopted`.
- If one side is a network share, it could lead back to the originals. So each file there must have a change time that shows that it is
  another one, more than 2 seconds after its modification time and apart from that of the original. Not every share has such times,
  and without them the folder isn't recorded.
- A new plan leaves out what is recorded as a verified copy at the same place already, unless it was
  [copied back](#copy-a-folder-back), and says so.

## Remove the originals
After that, the archive has the only copy, so look at the copies first. Without a flag, `diskmap apply <plan>` lists what is
recorded as copied and prints the removal code, which is another one than for the copy. A removal deletes the originals that
still match their copy:

```sh
diskmap apply <plan>                   # list them and print the removal code
diskmap apply <plan> --remove <code>   # compare them with their copies, then delete them
```

- The code covers everything that was copied with this plan file, also if its drive isn't connected now. It changes when another
  entry is copied, or when a copy back of one begins. diskmap doesn't ask again.
- All of the copy is read again and must still have the recorded content before anything of an entry is deleted. Each original must
  still be the file that was copied, and is read again too, right before it goes. This takes about as long as the copy did.
- If anything differs, is [protected](#protect-files-and-projects) or can't be read, the entry stays and the next one follows. If an
  original changed, the copy has the version from before, and you decide by hand which one to keep.
- Only what was copied is deleted. A file that you added since stays, with the folders that hold it. So does a `.DS_Store` that
  Finder changed. The output lists them. It counts symlinks as files.
- A failure in the middle of an entry stops the run, and so does Ctrl-C. Run the same command again to go on with what is
  left. The exit code is 1 unless everything the code covers was finished.
- A crash after the last original went, but before that was recorded, can leave an entry as `removing` for good. diskmap can't tell
  that from a drive that isn't mounted. Nothing is lost then, and the other entries aren't held up.
- Local Time Machine snapshots can hold the space for about a day.

In [the viewer](interactive.md), move mode copies a plan and then removes the originals with one key. A failed copy, a stop or a new
warning before the removal keeps all originals.

## Copy a folder back
`diskmap back` copies a moved folder from the archive to where it came from. `diskmap moves` shows the IDs:

```sh
diskmap back <move ID>                    # check it and print the approval code
diskmap back <move ID> --approve <code>   # copy it back
```

[The viewer](interactive.md) can do this too, without the ID and the code: press `m` on the report.

- The archived copy stays as it is, and the record keeps the move as `returned`. A new plan can offer the folder again. To
  keep it where it is now, [protect](#protect-files-and-projects) it.
- Only the recorded files are copied, first to `.diskmap-staging` in the folder above the original place. The copy is read back,
  its contents are compared with the record, and only then is it put in place. It gets the recorded times and permissions.
  Extended attributes come from the archived copy, but the record can't show whether they are complete.
- Nothing at the original place is replaced or merged. If anything has the name already, also in another case, it is refused.
  Single files can go back into a folder with other files. A `.DS_Store` that is there stays.
- It is also refused if anything in the archived copy is missing or differs, if its drive isn't connected, if there is too little
  room, if the original place is protected, or if the folder that held the original isn't there. diskmap never makes that folder,
  because it can be on a drive that isn't connected. The check lists every reason and what you can do.
- Ctrl-C removes the unfinished copy. After that, a crash or a power loss, run the same command again: it finishes what is in place
  already, or removes what is left in the staging folder and copies again. `diskmap back <move ID>` says first which of them it will do.
  If it can do neither, it changes nothing and says what is left. Don't delete that staging folder by hand: files that aren't in place
  yet can be in it.
- Once a copy back has begun, its originals can't be removed with the old plan anymore. While it is interrupted and its staging folder
  is there, new plans leave the folder out and say so.

## Protect files and projects
List what has to stay where it is in the config:

```toml
[protect]
paths = ["~/Documents/taxes", "~/Projects/app"]
```

- diskmap never moves a protected file or folder, anything in it, or a folder that holds it. It also never moves anything
  into it. For a project, list its folder: that covers its build output too.
- Unlike `scan.exclude`, protected paths are still scanned, and reports show their size.
- The config is read again for each command, so a new entry also stops a plan that you saved or approved earlier.
- A path stays protected while nothing is there. `diskmap doctor` lists all protected paths and warns about missing ones.
- If a protected path goes through symlinks, those stay in place too. A symlink inside a protected folder is kept, but what
  it leads to is only protected if you list that as well.
- Reports and the viewer mark what is protected, also a folder that only holds something protected. It counts in the
  totals, but not in what they call eligible for cleanup. Build output is marked for its own folders, not
  for others in the project.
- They show no cleanup command for a protected cache, nor for another one that the same command cleans. That goes by
  the usual cache folders of each tool by name, whether the scan covered them or not. diskmap doesn't know a cache in a
  folder of your own, like a custom `GOMODCACHE` or a usual folder that is a link to another drive, so protecting that
  doesn't take the command away from the tool's other folders.

