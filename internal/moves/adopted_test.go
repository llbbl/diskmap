package moves

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// downgrade makes a file as an earlier diskmap left it.
func (p place) downgrade(t *testing.T, i int) {
	t.Helper()
	p.sql(t, i, "ALTER TABLE moves DROP COLUMN adopted")
	p.sql(t, i, "PRAGMA user_version = 1")
}

func TestRecord_KeepsAdopted(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	m := sample()
	m.Adopted = true
	id, err := r.Begin(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Verify(id, sampleFiles()); err != nil {
		t.Fatal(err)
	}
	reach(t, r, ways["verified"])
	shut(t, r)
	for _, m := range p.same(t).Moves {
		if m.Adopted != (m.ID == id) {
			t.Errorf("move %+v", m)
		}
	}

	// The mark is covered by the hash of the move.
	for i := range p.paths {
		p.sql(t, i, "UPDATE moves SET adopted = 0")
	}
	list, err := Read(p.data, p.config)
	if err != nil {
		t.Fatal(err)
	}

	for _, m := range list.Moves {
		if _, err := ReadFiles(p.data, p.config, m); (err != nil) != (m.ID == id) {
			t.Errorf("files of %s: %v", m.ID, err)
		}
	}
}

func TestOpen_UpgradesVersion1(t *testing.T) {
	for name, old := range map[string][]int{"both": {0, 1}, "data_dir": {0}, "config": {1}} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t)
			r := p.open(t)
			for _, way := range ways {
				reach(t, r, way)
			}
			shut(t, r)
			want := p.same(t)
			for _, i := range old {
				p.downgrade(t, i)
			}

			before := p.disk(t)
			list, err := Read(p.data, p.config)
			if err != nil || !reflect.DeepEqual(list.Moves, want.Moves) || len(list.Notes) != 0 {
				t.Errorf("read %+v, %v", list, err)
			}
			p.unchanged(t, before)

			r = p.open(t)
			if now := p.same(t); !reflect.DeepEqual(now, want) {
				t.Errorf("upgraded to %+v, want %+v", now, want)
			}
			reach(t, r, ways["done"])
			shut(t, r)
			for i := range p.paths {
				db, err := open(p.paths[i], readOnly)
				if err != nil {
					t.Fatal(err)
				}
				if db.version != schemaVersion {
					t.Errorf("file %d has version %d", i, db.version)
				}
				_ = db.Close()
			}
		})
	}
}

func TestOpen_UpgradesBesideAMissingFile(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	reach(t, r, ways["verified"])
	shut(t, r)
	want := p.same(t)
	p.downgrade(t, 0)
	if err := os.Remove(p.paths[1]); err != nil {
		t.Fatal(err)
	}
	shut(t, p.open(t))
	if now := p.same(t); !reflect.DeepEqual(now, want) {
		t.Errorf("%+v, want %+v", now, want)
	}
}

func TestOpen_ContradictionIsNotUpgraded(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	reach(t, r, ways["copying"])
	shut(t, r)
	p.downgrade(t, 0)
	p.sql(t, 1, "UPDATE moves SET entry = 'other'")
	before := p.disk(t)
	if r, err := Open(p.data, p.config); err == nil {
		shut(t, r)
		t.Error("opened")
	} else if !strings.Contains(err.Error(), p.paths[0]) {
		t.Errorf("err = %v", err)
	}
	p.unchanged(t, before)
}
