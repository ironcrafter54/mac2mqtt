package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

// focusFixtureDB is the shape macOS 12.7.6 writes: a header plus one data entry
// holding the assertion and invalidation history.
const focusFixtureDB = `{
	"data": [
		{
			"storeAssertionRecords": [],
			"storeInvalidationRecords": [
				{"invalidationReason": "client-ended", "invalidationDateTimestamp": 817849157.548893}
			],
			"storeInvalidationRequestRecords": []
		}
	],
	"header": {"version": 8, "timestamp": 817882906.413399}
}`

const focusFixtureModes = `{
	"data": [
		{
			"modeConfigurations": {
				"com.apple.focus.work": {
					"automaticallyGenerated": false,
					"mode": {"name": "Work", "modeIdentifier": "com.apple.focus.work", "symbolImageName": "person.lanyardcard.fill"}
				},
				"com.apple.focus.mindfulness": {
					"automaticallyGenerated": false,
					"mode": {"name": "Mindfulness", "modeIdentifier": "com.apple.focus.mindfulness", "symbolImageName": "apple.mindfulness"}
				},
				"com.apple.donotdisturb.mode.default": {
					"automaticallyGenerated": true,
					"mode": {"name": "Do Not Disturb", "modeIdentifier": "com.apple.donotdisturb.mode.default", "symbolImageName": "moon.fill"}
				},
				"com.apple.incomplete": {
					"mode": {"name": "", "modeIdentifier": "com.apple.incomplete"}
				}
			}
		}
	],
	"header": {"version": 2, "timestamp": 817882906.413399}
}`

// writeFocusFixture installs a fake Focus database in a temporary home
// directory and points HOME at it for the duration of the test.
func writeFocusFixture(t *testing.T) string {
	t.Helper()

	home := t.TempDir()
	dir := filepath.Join(home, focusDBDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Assertions.json"), []byte(focusFixtureDB), 0644); err != nil {
		t.Fatalf("write assertions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ModeConfigurations.json"), []byte(focusFixtureModes), 0644); err != nil {
		t.Fatalf("write modes: %v", err)
	}
	t.Setenv("HOME", home)
	return dir
}

func TestReadFocusModes(t *testing.T) {
	writeFocusFixture(t)

	modes := readFocusModes()
	if len(modes) != 3 {
		t.Fatalf("expected 3 usable modes (entry without a name must be skipped), got %d: %+v", len(modes), modes)
	}
	if modes[0].Name != "Do Not Disturb" || modes[0].Identifier != "com.apple.donotdisturb.mode.default" {
		t.Errorf("modes are not sorted by name, got %+v", modes)
	}
}

// TestReadFocusModesFlatShape covers databases that list the modes directly
// under data[] instead of nesting them under modeConfigurations.
func TestReadFocusModesFlatShape(t *testing.T) {
	dir := writeFocusFixture(t)
	flat := `{"data":[{"name":"Sleep","modeIdentifier":"com.apple.sleep.sleep-mode"}]}`
	if err := os.WriteFile(filepath.Join(dir, "ModeConfigurations.json"), []byte(flat), 0644); err != nil {
		t.Fatal(err)
	}

	modes := readFocusModes()
	if len(modes) != 1 || modes[0].Name != "Sleep" || modes[0].Identifier != "com.apple.sleep.sleep-mode" {
		t.Fatalf("got %+v, want the single Sleep mode", modes)
	}
}

func TestResolveFocusMode(t *testing.T) {
	modes := []focusMode{
		{Name: "Do Not Disturb", Identifier: "com.apple.donotdisturb.mode.default"},
		{Name: "Work", Identifier: "com.apple.focus.work"},
	}

	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"Work", "com.apple.focus.work", true},
		{"work", "com.apple.focus.work", true},
		{"  Do Not Disturb  ", "com.apple.donotdisturb.mode.default", true},
		{"com.apple.focus.work", "com.apple.focus.work", true},
		{"Sleep", "", false},
		{"", "", false},
	}

	for _, tc := range cases {
		mode, ok := resolveFocusMode(modes, tc.in)
		if ok != tc.ok || mode.Identifier != tc.want {
			t.Errorf("resolveFocusMode(%q) = (%q, %v), want (%q, %v)", tc.in, mode.Identifier, ok, tc.want, tc.ok)
		}
	}
}

func TestFocusModeName(t *testing.T) {
	modes := []focusMode{{Name: "Work", Identifier: "com.apple.focus.work"}}
	if got := focusModeName(modes, "com.apple.focus.work"); got != "Work" {
		t.Errorf("got %q, want Work", got)
	}
	// Unknown identifiers fall back to the identifier so nothing is lost.
	if got := focusModeName(modes, "com.apple.sleep.sleep-mode"); got != "com.apple.sleep.sleep-mode" {
		t.Errorf("got %q, want the identifier back", got)
	}
}

func TestFocusTimestamp(t *testing.T) {
	// 2001-01-01T00:00:00Z is the Apple epoch, so Unix 0 maps to -offset.
	if got := focusTimestamp(time.Unix(0, 0)); got != -focusAppleEpochOffset {
		t.Errorf("unix epoch maps to %v, want %v", got, -focusAppleEpochOffset)
	}
	// 2026-12-02T05:10:xx is around 817,883,012 seconds after 2001-01-01.
	if got := focusTimestamp(time.Unix(817883012+int64(focusAppleEpochOffset), 0)); got != 817883012 {
		t.Errorf("got %v, want 817883012", got)
	}
}

func TestNewUUIDv4(t *testing.T) {
	pattern := regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-4[0-9A-F]{3}-[89AB][0-9A-F]{3}-[0-9A-F]{12}$`)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		uuid, err := newUUIDv4()
		if err != nil {
			t.Fatalf("uuid: %v", err)
		}
		if !pattern.MatchString(uuid) {
			t.Fatalf("unexpected uuid format: %q", uuid)
		}
		if seen[uuid] {
			t.Fatalf("duplicate uuid: %q", uuid)
		}
		seen[uuid] = true
	}
}

func TestCurrentFocusEmpty(t *testing.T) {
	writeFocusFixture(t)
	if identifier, ok := currentFocus(); ok {
		t.Errorf("expected no active focus, got %q", identifier)
	}
}

func TestCurrentFocusActive(t *testing.T) {
	dir := writeFocusFixture(t)

	db := `{"data":[{"storeAssertionRecords":[
		{"assertionDetails":{"assertionDetailsIdentifier":"com.apple.focus.activity-manager",
		"assertionDetailsModeIdentifier":"com.apple.focus.work",
		"assertionDetailsReason":"user-action"},
		"assertionSource":{"assertionClientIdentifier":"com.apple.focus.activity-manager"},
		"assertionStartDateTimestamp":817882927.672967,
		"assertionUUID":"88CD5776-61E9-4BA7-A173-16D59547ED67"}],
		"storeInvalidationRecords":[]}],"header":{"version":8}}`
	if err := os.WriteFile(filepath.Join(dir, "Assertions.json"), []byte(db), 0644); err != nil {
		t.Fatal(err)
	}

	identifier, ok := currentFocus()
	if !ok || identifier != "com.apple.focus.work" {
		t.Errorf("got (%q, %v), want (com.apple.focus.work, true)", identifier, ok)
	}
}

// TestWriteFocusDBPreservesHistory is the regression test for the dangerous
// part of this feature: switching modes must not drop the invalidation history
// or the header that macOS keeps in the same file.
func TestWriteFocusDBPreservesHistory(t *testing.T) {
	dir := writeFocusFixture(t)
	path := filepath.Join(dir, "Assertions.json")

	db, _, err := readFocusDB()
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	record := map[string]interface{}{
		"assertionDetails": map[string]interface{}{
			"assertionDetailsIdentifier":     focusClientIdentifier,
			"assertionDetailsModeIdentifier": "com.apple.focus.work",
			"assertionDetailsReason":         "user-action",
		},
		"assertionSource":             map[string]interface{}{"assertionClientIdentifier": focusClientIdentifier},
		"assertionStartDateTimestamp": focusTimestamp(time.Unix(817883012, 0)),
		"assertionUUID":               "11111111-2222-4333-8444-555555555555",
	}
	entry := focusDataEntry(db)
	entry["storeAssertionRecords"] = []interface{}{record}

	if err := writeFocusDB(db, path); err != nil {
		t.Fatalf("write: %v", err)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var written struct {
		Data []struct {
			Assertions  []map[string]interface{} `json:"storeAssertionRecords"`
			Invalidated []map[string]interface{} `json:"storeInvalidationRecords"`
			Requests    []interface{}            `json:"storeInvalidationRequestRecords"`
		} `json:"data"`
		Header struct {
			Version   int     `json:"version"`
			Timestamp float64 `json:"timestamp"`
		} `json:"header"`
	}
	if err := json.Unmarshal(content, &written); err != nil {
		t.Fatalf("unmarshal written db: %v", err)
	}

	if len(written.Data) != 1 || len(written.Data[0].Assertions) != 1 {
		t.Fatalf("expected exactly one assertion, got %s", content)
	}
	if got := written.Data[0].Assertions[0]["assertionUUID"]; got != "11111111-2222-4333-8444-555555555555" {
		t.Errorf("assertion uuid = %v", got)
	}
	if len(written.Data[0].Invalidated) != 1 {
		t.Errorf("invalidation history was dropped: %s", content)
	}
	if written.Data[0].Requests == nil {
		t.Errorf("storeInvalidationRequestRecords was dropped: %s", content)
	}
	// The version is preserved, but the timestamp must be refreshed on every
	// write so the sync manager does not treat the store as unchanged.
	if written.Header.Version != 8 {
		t.Errorf("header version was not preserved: %+v", written.Header)
	}
	if written.Header.Timestamp <= 817882906.413399 {
		t.Errorf("header timestamp was not advanced: %+v", written.Header)
	}
}

func TestFocusDataEntryCreatesMissingData(t *testing.T) {
	db := map[string]interface{}{}
	entry := focusDataEntry(db)
	entry["storeAssertionRecords"] = []interface{}{}

	data, ok := db["data"].([]interface{})
	if !ok || len(data) != 1 {
		t.Fatalf("data was not created: %+v", db)
	}
	if _, ok := data[0].(map[string]interface{})["storeAssertionRecords"]; !ok {
		t.Fatalf("entry was not stored back into data[0]: %+v", data[0])
	}
}

func TestFocusTimestampIsAppleEpoch(t *testing.T) {
	// 2026-12-02T05:00:00Z must land close to 817,8xx,xxx, i.e. seconds since
	// 2001-01-01, not the ~2.77e9 that results from adding the offset.
	got := focusTimestamp(time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC))
	want := float64(time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC).Unix()) - focusAppleEpochOffset
	if got != want {
		t.Fatalf("focusTimestamp = %v, want %v", got, want)
	}
	if got > 1e9 {
		t.Fatalf("focusTimestamp = %v looks like Unix+offset (future-dated), want Apple epoch", got)
	}
}

func TestLocalFocusDeviceIDFromTriggerRecords(t *testing.T) {
	db := map[string]interface{}{}
	entry := focusDataEntry(db)
	entry["storeInvalidationRecords"] = []interface{}{
		map[string]interface{}{
			"invalidationAssertion": map[string]interface{}{
				"assertionSource": map[string]interface{}{
					"assertionClientIdentifier":       "com.apple.donotdisturb.trigger.driving",
					"assertionSourceDeviceIdentifier": "6571912C-A087-4276-A28C-E5BB1FB18DCC",
				},
			},
		},
	}
	if got := localFocusDeviceID(entry); got != "6571912C-A087-4276-A28C-E5BB1FB18DCC" {
		t.Fatalf("got %q", got)
	}
	// No local trigger records means no identifier; callers must cope with "".
	if got := localFocusDeviceID(focusDataEntry(map[string]interface{}{})); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestInvalidateActiveAssertions(t *testing.T) {
	db := map[string]interface{}{}
	entry := focusDataEntry(db)
	entry["storeAssertionRecords"] = []interface{}{
		map[string]interface{}{
			"assertionDetails": map[string]interface{}{"assertionDetailsModeIdentifier": "com.apple.focus.work"},
			"assertionUUID":    "11111111-1111-4111-8111-111111111111",
		},
	}
	if err := invalidateActiveAssertions(entry, "user-changed-state", "6571912C-A087-4276-A28C-E5BB1FB18DCC"); err != nil {
		t.Fatal(err)
	}
	invalidations, _ := entry["storeInvalidationRecords"].([]interface{})
	if len(invalidations) != 1 {
		t.Fatalf("got %d invalidations, want 1", len(invalidations))
	}
	record, _ := invalidations[0].(map[string]interface{})
	if record["invalidationReason"] != "user-changed-state" {
		t.Errorf("reason = %v", record["invalidationReason"])
	}
	source, _ := record["invalidationSource"].(map[string]interface{})
	if source["assertionSourceDeviceIdentifier"] != "6571912C-A087-4276-A28C-E5BB1FB18DCC" {
		t.Errorf("device identifier not recorded: %v", source)
	}
	requests, _ := entry["storeInvalidationRequestRecords"].([]interface{})
	if len(requests) != 1 {
		t.Fatalf("got %d invalidation requests, want 1", len(requests))
	}
	// The active assertions are left in place; callers clear them afterwards.
	if records, _ := entry["storeAssertionRecords"].([]interface{}); len(records) != 1 {
		t.Fatalf("active assertions were removed")
	}
	// Invalidating twice with nothing active is a no-op.
	entry["storeAssertionRecords"] = []interface{}{}
	if err := invalidateActiveAssertions(entry, "user-changed-state", ""); err != nil {
		t.Fatal(err)
	}
	if invalidations, _ := entry["storeInvalidationRecords"].([]interface{}); len(invalidations) != 1 {
		t.Fatalf("no-op invalidation added records")
	}
}

func TestWriteFocusDBAdvancesHeaderTimestamp(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/Assertions.json"
	db := map[string]interface{}{
		"data":   []interface{}{map[string]interface{}{"storeAssertionRecords": []interface{}{}}},
		"header": map[string]interface{}{"version": 8, "timestamp": 100.0},
	}
	if err := writeFocusDB(db, path); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]interface{}{}
	if err := json.Unmarshal(written, &got); err != nil {
		t.Fatal(err)
	}
	header, _ := got["header"].(map[string]interface{})
	ts, _ := header["timestamp"].(float64)
	if ts < 817000000 {
		t.Fatalf("header timestamp = %v, want a fresh Apple-epoch value", ts)
	}
	if header["version"] != 8.0 {
		t.Fatalf("version = %v, want 8 preserved", header["version"])
	}
}
