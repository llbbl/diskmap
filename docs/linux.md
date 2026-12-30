# Linux

For using diskmap on Linux: what works there and what is refused. Back to the [README](../README.md).

- These work: `scan`, `classify`, `report`, `files`, `dev`, `duplicates`, `diff`, `history`, `import`, `doctor`, and `rust-targets` to a mounted
  ext4, xfs or btrfs drive.
- `apply` doesn't work, because Linux has no last-use dates that diskmap could plan from. `plan` stays empty for the same reason.
- `timemachine` is refused, because Time Machine exists only on macOS.
- `scan --destination` is refused, because diskmap can't check which drive or share is mounted. So `present` has nothing to compare with.
- diskmap can't check which drive is mounted, so make sure that it is the right one before you use `rust-targets --apply`.
- It builds and passes CI on Ubuntu (amd64, ext4), but hasn't been used on real hardware. xfs, btrfs, network shares and arm64
  are untried.


