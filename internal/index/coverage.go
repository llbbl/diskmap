package index

// Reason says why the contents of a folder are missing from an index. Someone comparing two
// indexes must treat what is below such a folder as unknown, not as deleted.
type Reason string

const (
	Unreadable      Reason = "unreadable"       // an error hid some or all of the contents
	Protected       Reason = "protected"        // the same, in a system folder that keeps users out
	Vanished        Reason = "vanished"         // it was gone when its turn came
	Excluded        Reason = "excluded"         // the user asked to leave it out
	ExcludedFiles   Reason = "excluded-files"   // only files directly in it, which Scope.Exclude names
	OtherFilesystem Reason = "other-filesystem" // a mount below a root of a one-filesystem scan
	Virtual         Reason = "virtual"          // such as /proc, which holds no stored data
	Placeholder     Reason = "placeholder"      // listing it would download it from a cloud service
	Duplicate       Reason = "duplicate"        // indexed under its other path
)

// Scope is what a scan was asked to leave out.
type Scope struct {
	Exclude       []string `json:"exclude"` // full paths, with symlinks resolved
	OneFilesystem bool     `json:"one_filesystem"`
}
