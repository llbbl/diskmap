package mount

import (
	"encoding/binary"
	"testing"
)

func TestMissing(t *testing.T) {
	const other = 0x1 // a capability that doesn't matter here
	reply := func(words ...uint32) []byte {
		var b []byte
		for _, w := range words {
			b = binary.NativeEndian.AppendUint32(b, w)
		}
		return b
	}
	for name, tc := range map[string]struct {
		reply                     []byte
		noRenameExcl, noHardLinks bool
	}{
		"both supported":        {reply(volCapFmtHardLinks, volCapIntRenameExcl, 0, 0, volCapFmtHardLinks, volCapIntRenameExcl, 0, 0), false, false},
		"no exclusive rename":   {reply(volCapFmtHardLinks, other, 0, 0, volCapFmtHardLinks, volCapIntRenameExcl|other, 0, 0), true, false},
		"no hard links":         {reply(other, volCapIntRenameExcl, 0, 0, volCapFmtHardLinks|other, volCapIntRenameExcl, 0, 0), false, true},
		"neither":               {reply(0, 0, 0, 0, volCapFmtHardLinks, volCapIntRenameExcl, 0, 0), true, true},
		"not valid":             {reply(0, 0, 0, 0, other, other, 0, 0), false, false},
		"bits in another word":  {reply(0, 0, 0, 0, volCapIntRenameExcl, volCapFmtHardLinks, 0, 0), false, false},
		"set but not valid":     {reply(volCapFmtHardLinks, volCapIntRenameExcl, 0, 0, 0, 0, 0, 0), false, false},
		"cut off":               {reply(0, 0, 0, 0, volCapFmtHardLinks, volCapIntRenameExcl, 0), false, false},
		"empty":                 {[]byte{}, false, false},
		"none, the call failed": {nil, false, false},
	} {
		if noRenameExcl, noHardLinks := missing(tc.reply); noRenameExcl != tc.noRenameExcl || noHardLinks != tc.noHardLinks {
			t.Errorf("%s: %v, %v, want %v, %v", name, noRenameExcl, noHardLinks, tc.noRenameExcl, tc.noHardLinks)
		}
	}
}

func TestVolumeAttr_Capabilities(t *testing.T) {
	v, err := Lookup(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if v.FileSystem != "apfs" || !v.Local {
		t.Skip("the temp folder is not on a local APFS volume")
	}
	if got := capabilities(v.MountPoint); len(got) != capabilitiesSize {
		t.Errorf("%d bytes for %s, want %d", len(got), v.MountPoint, capabilitiesSize)
	}
}
