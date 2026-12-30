# The viewer

For scanning and browsing in a terminal, without typing a command for each step. Back to the [README](../README.md).

Scan, browse and read the report in one place:

```sh
diskmap tui
```

- **Browse** shows the folders of a scan with their sizes. In a classified scan it also shows what a folder is, such as build
  output or a tool cache, and when a project was last active. Press `e` on a folder to estimate what
  removing it would free. Press `s` to sort by size, by date or by name, where the date is the last change of a file or of the
  newest file in a folder, the longest unchanged come first, and those without a known date come last.
- **Reports** has the sections of `diskmap report`, with the evidence for the selected row. Enter shows its folder in Browse,
  and Esc leads back. Press `f` for the list of `diskmap files`, where Enter shows the file in Browse and `d` goes to
  the next age: 90, 180 or 365 days, or `nas_after_days`. Press `p` for the preview of `diskmap plan`: it checks the
  folders on the disk and moves nothing. There, Space leaves a folder out or puts it back, and `s`
  saves the rest of the plan as `--save` does. On the report, press `a` for the saved plans: Enter checks one as
  `diskmap apply <plan>` does. There, press `c` and then `y` to copy, as `--approve` does, or `D` and then `y` to
  [delete the originals](moves.md#remove-the-originals) of what was copied, as `--remove` does. No code has to be typed.
  Esc stops a copy or a removal safely, and quitting asks first. Originals that are gone by then stay gone.
- On the saved plans or a checked one, `M` switches **move mode** on or off. While it is on, a line on every page says so, and a
  checked plan says what `y` would do: copy, verify, then delete the originals, also those of folders copied earlier with
  the same plan. So far `y` does nothing there. The move itself comes with the next change. The mode is off at every start.
- On the report, press `m` for the **moved folders**, the newest first, with the states of `diskmap moves`. Enter checks if one can be
  [copied back](moves.md#copy-a-folder-back), as `diskmap back` does, and says why if it can't. If it can, `y` copies it back. After
  an interruption, the check says what is left to do, and `y` does that. Esc stops the check or the copy. Once files are being put in
  place, the rest follows. Quitting asks first. `r` reads the list or checks again. The archived copy stays.
- **History** opens earlier scans and compares two of them. Press `c` on one scan and then on another. The one that ended
  first is the old side, and `x` swaps them. Enter on a row shows its folder in Browse, in the scan that has it.
- **Doctor** checks the setup, and **New scan** scans or imports and then classifies.
- A removal of originals is the only way the viewer deletes files you scanned. It never runs a cleanup command. Press `?` for all keys.
