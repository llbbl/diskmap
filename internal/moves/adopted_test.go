package moves

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// downgrade makes a file as an earlier diskmap left it.
func (p place) downgrade(t *testing.T, i, version int) {
	t.Helper()
	p.sql(t, i, "ALTER TABLE moves DROP COLUMN returned_at; ALTER TABLE moves DROP COLUMN returning_at; PRAGMA user_version = 2")
	if version == 1 {
		p.sql(t, i, "ALTER TABLE moves DROP COLUMN adopted; PRAGMA user_version = 1")
	}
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

func TestOpen_UpgradesEarlierVersions(t *testing.T) {
	for name, old := range map[string][2]int{"both 1": {1, 1}, "data_dir 1": {1, 3}, "config 1": {3, 1}, "both 2": {2, 2}, "data_dir 2": {2, 3}, "config 2": {3, 2}, "1 and 2": {1, 2}} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t)
			r := p.open(t)
			for _, way := range ways {
				if !slices.Contains(way, returning) {
					reach(t, r, way)
				}
			}
			shut(t, r)
			want := p.same(t)
			for i, version := range old {
				if version < schemaVersion {
					p.downgrade(t, i, version)
				}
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
			reach(t, r, ways["returned"])
			shut(t, r)
			p.same(t)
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
	p.downgrade(t, 0, 1)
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
	p.downgrade(t, 0, 1)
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

// A file that wasn't changed yet has no column for the mark, while the other one has it.
func TestRead_OnlyOneFileHasTheMark(t *testing.T) {
	for _, step := range []State{returning, Returned} {
		for ahead := range 2 {
			p := newPlace(t)
			r := p.open(t)
			id := reach(t, r, ways["done"])
			shut(t, r)
			behind, err := os.ReadFile(p.paths[1-ahead])
			if err != nil {
				t.Fatal(err)
			}
			r = p.open(t)
			if err := r.BeginReturn(id); err != nil {
				t.Fatal(err)
			}
			if step == Returned {
				if err := r.Change(id, Returned); err != nil {
					t.Fatal(err)
				}
			}
			shut(t, r)
			want := p.same(t)
			if err := os.WriteFile(p.paths[1-ahead], behind, 0o600); err != nil {
				t.Fatal(err)
			}
			p.downgrade(t, 1-ahead, 2)
			before := p.disk(t)
			list, err := Read(p.data, p.config)
			if err != nil || !reflect.DeepEqual(list.Moves, want.Moves) || list.Unusable || len(list.Notes) != 1 || !strings.Contains(list.Notes[0], "differ about 1 move,") {
				t.Errorf("read %+v, %v, want %+v", list, err, want.Moves)
			}
			p.unchanged(t, before)
			shut(t, p.open(t))
			if now := p.same(t); !reflect.DeepEqual(now, want) {
				t.Errorf("repaired to %+v, want %+v", now, want)
			}
		}
	}
}

// Both files are from a newer diskmap, as they are for an earlier one after this one has used them.
func TestOpenAndRead_BothNewer(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	reach(t, r, ways["returned"])
	shut(t, r)
	for i := range p.paths {
		p.sql(t, i, fmt.Sprint("PRAGMA user_version = ", schemaVersion+1))
	}
	before := p.disk(t)
	want := fmt.Sprintf("it has version %d, from a newer diskmap. This one only knows version %d, so use the newer one", schemaVersion+1, schemaVersion)
	if list, err := Read(p.data, p.config); err == nil || !strings.Contains(err.Error(), want) || len(list.Moves) != 0 {
		t.Errorf("read %+v, %v", list, err)
	}
	if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v", err)
	}
	p.unchanged(t, before)
}

// The first file already has the last of the new columns, so its upgrade fails after the steps before that.
func TestOpen_UpgradeIsAllOrNothing(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	reach(t, r, ways["done"])
	shut(t, r)
	for i := range p.paths {
		p.downgrade(t, i, 1)
	}
	p.sql(t, 0, "ALTER TABLE moves ADD COLUMN returned_at INTEGER")
	before := p.disk(t)
	if r, err := Open(p.data, p.config); err == nil {
		shut(t, r)
		t.Error("opened")
	} else if !strings.Contains(err.Error(), "bring "+p.paths[0]+" to version 3") || !strings.Contains(err.Error(), "duplicate column name: returned_at") {
		t.Errorf("err = %v", err)
	}
	p.unchanged(t, before)
	for i := range p.paths {
		db, err := open(p.paths[i], readOnly)
		if err != nil {
			t.Fatal(err)
		}
		if db.version != 1 {
			t.Errorf("file %d has version %d", i, db.version)
		}
		_ = db.Close()
	}
}

func TestSchema_RefusesAMarkWithoutACopy(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	reach(t, r, ways["failed late"])
	begin(t, r)
	shut(t, r)
	for _, column := range []string{"returning_at", "returned_at"} {
		for _, where := range []string{"failed_at IS NOT NULL", "verified_at IS NULL"} {
			if err := exe(p.paths[0], "UPDATE moves SET "+column+" = 1 WHERE "+where); err == nil {
				t.Errorf("%s where %s: no error", column, where)
			}
		}
	}
}
