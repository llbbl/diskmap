// Package mount looks up the volume that a path is on. It changes nothing.
package mount

// Volume describes the volume a path is on.
type Volume struct {
	Mounted     bool   // the path itself is the top folder of the volume
	MountPoint  string // where the volume is mounted, empty if unknown
	FileSystem  string // empty if unknown
	Local       bool
	UUID        string // empty if the volume doesn't report one
	Device      uint64
	Free, Total uint64
}
