package walk

import "golang.org/x/sys/unix"

func alias(string) string { return "" }

func stored(path string) string { return path }

func duplicate(_, _ string) bool { return false }

// virtual reports whether path is on a filesystem that holds no stored data. Files in memory
// count as stored only if the user chose that folder: /dev has the same type as they do.
func virtual(path string, root bool) bool {
	var st unix.Statfs_t
	if retry(func() error { return unix.Statfs(path, &st) }) != nil {
		return false
	}
	switch uint32(st.Type) {
	case unix.PROC_SUPER_MAGIC, unix.SYSFS_MAGIC, unix.CGROUP_SUPER_MAGIC, unix.CGROUP2_SUPER_MAGIC,
		unix.DEVPTS_SUPER_MAGIC, unix.DEBUGFS_MAGIC, unix.TRACEFS_MAGIC, unix.SECURITYFS_MAGIC,
		unix.SELINUX_MAGIC, unix.SMACK_MAGIC, unix.BPF_FS_MAGIC, unix.PSTOREFS_MAGIC,
		unix.EFIVARFS_MAGIC, unix.HUGETLBFS_MAGIC, unix.BINFMTFS_MAGIC, unix.AUTOFS_SUPER_MAGIC,
		unix.NSFS_MAGIC, unix.RDTGROUP_SUPER_MAGIC, unix.XENFS_SUPER_MAGIC,
		0x19800202, // mqueue
		0x62656570, // configfs
		0x65735543: // fusectl
		return true
	case unix.TMPFS_MAGIC, unix.RAMFS_MAGIC:
		return !root
	}
	return false
}

func placeholder(*unix.Stat_t) bool { return false }

func protected(_, _ string, _ error) bool { return false }
