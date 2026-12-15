package node

// Upgrading legacy node sidecars (<id>.bson) to the current node schema.
//
// Old Shock installations upgraded their database in place at startup
// (shock-server/versions: ACL schema 2, Node schema 2, 3 and 4). Those steps
// changed MongoDB documents but mostly not the .bson sidecars next to the data
// files, so the sidecars of an old installation can still be in an older
// layout. To migrate without stepping MongoDB through every major version, the
// server is started on an empty database with --reload and every sidecar is
// upgraded here, in Go, before it is stored.
//
// The upgrades mirror versions.go. A sidecar carries no schema version, so the
// steps that are not self-limiting are gated on a marker in the raw document:
// every Shock with Node schema 4 or later (April 2015 onwards) writes the key
// file.created_on, older ones never do. A sidecar without it is "pre-v4".
//
//   - ACL v2 (pre-v4 only): owner "" -> "public"; read/write/delete lists that
//     are empty arrays -> ["public"]. Current nodes can legitimately have empty
//     lists (a user removed themselves); they must not become public.
//   - Node v2: the old top-level "public" field has no Node field and is
//     dropped by decoding; its presence only triggers a sidecar rewrite.
//   - Node v3: a "parts" node without file.checksum.md5, without parts in the
//     document and with <dir>/parts/parts.json gets its parts list from that
//     file. ReloadNode removes parts.json once the upgraded node is stored.
//   - Node v4 (pre-v4 only): nodes with a non-empty md5 get File.CreatedOn and
//     each index's CreatedOn from the mtime of the data / index file when they
//     are zero (current time if the file is missing, as versions.go did).
//
// Unlike versions.go (which called node.Save for v3 and v4), the upgrades do not
// touch Version, VersionParts, LastModified or Revisions: a schema migration is
// not a modification of the node.
//
// In addition, node dates stored as strings (Shock before April 2014) are
// decoded leniently, as mgo did, instead of failing the whole reload.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Names of the upgrade steps reported by UpgradeLegacy.
const (
	LegacyACLv2       = "acl-v2"
	LegacyNodeV2      = "node-v2"
	LegacyNodeV3      = "node-v3"
	LegacyNodeV4      = "node-v4"
	LegacyStringDates = "string-dates"
)

// SidecarInfo holds schema facts that are only visible in the raw sidecar
// document, not in the decoded Node.
type SidecarInfo struct {
	PreV4       bool // no file.created_on key: written before Node schema 4
	HasPublic   bool // top-level "public" key: Node schema 1
	StringDates bool // at least one date was stored as a string
}

// legacyNow is the time used by the Node v4 step when a file is missing.
var legacyNow = time.Now

// DecodeSidecar decodes a node .bson sidecar written by this or an older,
// mgo-based Shock and reports the legacy markers found in it.
func DecodeSidecar(b []byte) (*Node, SidecarInfo, error) {
	var info SidecarInfo
	raw := bson.Raw(b)
	if err := raw.Validate(); err != nil {
		return nil, info, err
	}
	if _, err := raw.LookupErr("file", "created_on"); err != nil {
		info.PreV4 = true
	}
	if _, err := raw.LookupErr("public"); err == nil {
		info.HasPublic = true
	}
	n := new(Node)
	if err := decodeSidecarDates(b, n, &info.StringDates); err != nil {
		return nil, info, err
	}
	return n, info, nil
}

// usZones are the zone abbreviations old Shock servers wrote with
// time.UnixDate; time.Parse only knows those of the local zone.
var usZones = map[string]int{
	"EST": -5 * 3600, "EDT": -4 * 3600, "CST": -6 * 3600, "CDT": -5 * 3600,
	"MST": -7 * 3600, "MDT": -6 * 3600, "PST": -8 * 3600, "PDT": -7 * 3600,
}

// parseLegacyDate parses a date string as written by old Shock servers
// (time.UnixDate) or in ISO form. ok is false when it cannot be parsed (e.g.
// "-", the LastModified of a never modified node); mgo left those zero.
func parseLegacyDate(s string) (t time.Time, ok bool) {
	if t, err := time.Parse(time.UnixDate, s); err == nil {
		if name, off := t.Zone(); off == 0 {
			if o, known := usZones[name]; known {
				t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.FixedZone(name, o))
			}
		}
		return t.UTC(), true
	}
	for _, layout := range []string{"2006-01-02T15:04:05.999Z07:00", time.RFC3339Nano} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// decodeSidecarDates decodes like decodeSidecar, but string values are
// accepted for time.Time fields; *sawString is set when that happened.
func decodeSidecarDates(b []byte, n *Node, sawString *bool) error {
	tTime := reflect.TypeOf(time.Time{})
	reg := bson.NewRegistry()
	def, err := reg.LookupDecoder(tTime)
	if err != nil {
		return err
	}
	reg.RegisterTypeDecoder(tTime, bson.ValueDecoderFunc(func(dc bson.DecodeContext, vr bson.ValueReader, val reflect.Value) error {
		if vr.Type() != bson.TypeString || !val.CanSet() || val.Type() != tTime {
			return def.DecodeValue(dc, vr, val)
		}
		s, err := vr.ReadString()
		if err != nil {
			return err
		}
		*sawString = true
		t, _ := parseLegacyDate(s)
		val.Set(reflect.ValueOf(t))
		return nil
	}))
	dec := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(b)))
	dec.SetRegistry(reg)
	dec.DefaultDocumentMap()
	return dec.Decode(n)
}

// UpgradeLegacy upgrades a decoded sidecar node to the current schema in
// memory. dir is the node directory (holding <id>.data, idx/ and parts/). It
// returns the names of the steps that changed the node or require the sidecar
// to be rewritten; none for a current-schema node. It does not write or remove
// any file and is idempotent: calling it again on its result returns no steps.
func UpgradeLegacy(n *Node, info SidecarInfo, dir string) (steps []string, err error) {
	if info.StringDates {
		steps = append(steps, LegacyStringDates)
	}
	if info.PreV4 && upgradeACLv2(n) {
		steps = append(steps, LegacyACLv2)
	}
	if info.HasPublic {
		// nothing to do in memory: Node has no "public" field
		steps = append(steps, LegacyNodeV2)
	}
	changed, err := upgradeNodeV3(n, dir)
	if err != nil {
		return nil, err
	}
	if changed {
		steps = append(steps, LegacyNodeV3)
	}
	if info.PreV4 && upgradeNodeV4(n, dir) {
		steps = append(steps, LegacyNodeV4)
	}
	return steps, nil
}

// upgradeACLv2 mirrors the ACL schema 2 update: {"acl.owner": ""} and
// {"acl.<list>": {"$size": 0}}. $size only matches arrays, so a missing or
// null list (decoded as nil) is left alone.
func upgradeACLv2(n *Node) (changed bool) {
	if n.Acl.Owner == "" {
		n.Acl.Owner = "public"
		changed = true
	}
	for _, l := range []*[]string{&n.Acl.Read, &n.Acl.Write, &n.Acl.Delete} {
		if *l != nil && len(*l) == 0 {
			*l = append(*l, "public")
			changed = true
		}
	}
	return changed
}

func legacyPartsFile(dir string) string { return filepath.Join(dir, "parts", "parts.json") }

// upgradeNodeV3 mirrors the Node schema 3 update: query {"type": "parts",
// "file.checksum.md5": {"$exists": false}}, then load parts/parts.json when the
// document has no parts.
func upgradeNodeV3(n *Node, dir string) (changed bool, err error) {
	if n.Type != "parts" || n.Parts != nil {
		return false, nil
	}
	if _, hasMD5 := n.File.Checksum["md5"]; hasMD5 {
		return false, nil
	}
	b, err := os.ReadFile(legacyPartsFile(dir))
	if err != nil {
		return false, nil // like versions.go: no readable parts.json, nothing to do
	}
	pl := &PartsList{}
	if err := json.Unmarshal(b, &pl); err != nil {
		return false, fmt.Errorf("%s: %w", legacyPartsFile(dir), err)
	}
	if pl == nil { // parts.json holding "null"
		return false, nil
	}
	n.Parts = pl
	return true, nil
}

// legacyMtime returns the mtime of path, or legacyNow() when it cannot be read,
// truncated to what BSON stores.
func legacyMtime(path string) time.Time {
	t := legacyNow()
	if fi, err := os.Stat(path); err == nil {
		t = fi.ModTime()
	}
	return t.UTC().Truncate(time.Millisecond)
}

// upgradeNodeV4 mirrors the Node schema 4 update (with timestamps from disk):
// nodes with a non-empty md5 get file and index creation times.
func upgradeNodeV4(n *Node, dir string) (changed bool) {
	if md5, ok := n.File.Checksum["md5"]; !ok || md5 == "" {
		return false
	}
	if n.File.CreatedOn.IsZero() {
		fp := n.File.Path
		if fp == "" {
			fp = filepath.Join(dir, n.Id+".data")
		}
		n.File.CreatedOn = legacyMtime(fp)
		changed = true
	}
	for name, info := range n.Indexes {
		if info == nil || !info.CreatedOn.IsZero() {
			continue
		}
		info.CreatedOn = legacyMtime(filepath.Join(dir, "idx", name+".idx"))
		changed = true
	}
	return changed
}

// writeSidecar writes the current-format sidecar of n to path (atomically,
// via a temporary file in the same directory).
func writeSidecar(n *Node, path string) error {
	b, err := encodeSidecar(n)
	if err != nil {
		return fmt.Errorf("(bson.Marshal) %w", err)
	}
	if len(b) >= DocumentMaxByte {
		return fmt.Errorf("bson document size is greater than limit of %d bytes", DocumentMaxByte)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Chmod(0600)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReloadNode stores the node of the node directory path in the database from
// its <id>.bson sidecar. Legacy sidecars are upgraded first (see UpgradeLegacy);
// when that changed anything the sidecar is rewritten in the current format
// before the database is updated, and a migrated parts/parts.json is removed
// afterwards. It returns the upgrade steps applied.
func ReloadNode(path string) (steps []string, err error) {
	id := filepath.Base(path)
	sidecar := path + "/" + id + ".bson"
	b, err := os.ReadFile(sidecar)
	if err != nil {
		return nil, err
	}
	n, info, err := DecodeSidecar(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sidecar, err)
	}
	if n.Id != id {
		// a sidecar copied or restored into the directory of another node
		return nil, fmt.Errorf("%s: is the document of node %q, not of %s", sidecar, n.Id, id)
	}
	if steps, err = UpgradeLegacy(n, info, path); err != nil {
		return nil, err
	}
	if len(steps) > 0 {
		if err = writeSidecar(n, sidecar); err != nil {
			return nil, fmt.Errorf("%s: %w", sidecar, err)
		}
	}
	if err = dbUpsert(n); err != nil {
		return nil, err
	}
	for _, s := range steps {
		if s == LegacyNodeV3 {
			// the parts list now lives in the sidecar and the database
			if err = os.Remove(legacyPartsFile(path)); err != nil {
				return nil, err
			}
		}
	}
	return steps, nil
}
