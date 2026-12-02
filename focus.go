package main

// macOS Focus / Do Not Disturb control over MQTT.
//
// The mechanism is the one used by https://github.com/eugenehp/macos-focus (MIT):
// on macOS 12+ the Focus state lives in ~/Library/DoNotDisturb/DB/Assertions.json,
// and turning a Focus mode on means writing an assertion record into
// data[0].storeAssertionRecords and getting donotdisturbd to re-read the file.
// No private frameworks and no extra entitlements are needed, the database is
// owned by the logged-in user.
//
// Restarting donotdisturbd is enough for the state to take effect: Control
// Center picks the change up over XPC on its own (it logs
// "activeActivityDidChange"). Restarting Control Center is not required.

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

const (
	// focusAppleEpochOffset is 2001-01-01T00:00:00Z in Unix seconds, the epoch
	// the Focus database uses for its timestamps.
	focusAppleEpochOffset = 978307200.0

	// focusClientIdentifier is what macOS itself uses when the user picks a
	// mode in Control Center, so assertions written with it are treated as a
	// plain user action.
	focusClientIdentifier = "com.apple.focus.activity-manager"

	// focusOffSentinel is what we publish to the select state topic while no
	// Focus is active. Home Assistant resets a select on the literal "none".
	focusOffSentinel = "None"

	// focusOffOption is the dropdown entry that turns the active Focus off.
	focusOffOption = "Off"

	// focusHistoryLimit caps how much invalidation history we keep appending.
	focusHistoryLimit = 50

	// focusDBDir is relative to the user's home directory.
	focusDBDir = "Library/DoNotDisturb/DB"
)

// focusMode is one configured Focus mode as listed in ModeConfigurations.json.
type focusMode struct {
	Name       string `json:"name"`
	Identifier string `json:"modeIdentifier"`
}

var (
	focusStateMutex  sync.Mutex
	focusLastModeID  string // last mode we switched on, so the switch can turn it back on
	focusLastPublish string // last state published to MQTT, to avoid needless traffic
)

// focusFilePath returns the absolute path of a file inside the Focus database
// directory.
func focusFilePath(name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot locate home directory: %w", err)
	}
	return filepath.Join(home, focusDBDir, name), nil
}

// focusTimestamp converts a time to the Apple/CFAbsoluteTime representation
// used by the Focus database.
func focusTimestamp(t time.Time) float64 {
	// Subtract, not add: the database stores seconds since 2001-01-01.
	// Adding the offset puts records ~31 years in the future, and other
	// devices ignore assertions whose store date is in the future, so the
	// change never syncs over iCloud.
	return float64(t.UnixNano())/1e9 - focusAppleEpochOffset
}

// newUUIDv4 returns a random UUID in the upper case form the Focus database
// uses.
func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant RFC 4122
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])), nil
}

// readFocusModes lists the Focus modes configured on this Mac. An empty slice
// means Focus is unsupported (older macOS) or no modes are configured.
func readFocusModes() []focusMode {
	path, err := focusFilePath("ModeConfigurations.json")
	if err != nil {
		return nil
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil
	}

	// macOS 12+ nests the modes as data[0].modeConfigurations[<modeIdentifier>].mode,
	// older/other shapes list them directly under data[].
	var db struct {
		Data []struct {
			ModeConfigurations map[string]struct {
				Mode struct {
					Name           string `json:"name"`
					ModeIdentifier string `json:"modeIdentifier"`
				} `json:"mode"`
			} `json:"modeConfigurations"`
			Name           string `json:"name"`
			ModeIdentifier string `json:"modeIdentifier"`
		} `json:"data"`
	}
	if err := json.Unmarshal(content, &db); err != nil {
		log.Printf("Could not parse %s: %v", path, err)
		return nil
	}

	modes := make([]focusMode, 0, len(db.Data))
	for _, entry := range db.Data {
		for _, configuration := range entry.ModeConfigurations {
			name := configuration.Mode.Name
			identifier := configuration.Mode.ModeIdentifier
			if name == "" || identifier == "" {
				continue
			}
			modes = append(modes, focusMode{Name: name, Identifier: identifier})
		}
		if entry.Name != "" && entry.ModeIdentifier != "" {
			modes = append(modes, focusMode{Name: entry.Name, Identifier: entry.ModeIdentifier})
		}
	}

	// De-duplicate and sort so the Home Assistant dropdown is stable.
	seen := map[string]bool{}
	unique := modes[:0]
	for _, mode := range modes {
		if seen[mode.Identifier] {
			continue
		}
		seen[mode.Identifier] = true
		unique = append(unique, mode)
	}
	modes = unique
	sort.Slice(modes, func(i, j int) bool { return modes[i].Name < modes[j].Name })
	return modes
}

// resolveFocusMode maps what came in over MQTT (a mode name as offered in the
// select, or a raw mode identifier) to a configured mode.
func resolveFocusMode(modes []focusMode, value string) (focusMode, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return focusMode{}, false
	}
	for _, mode := range modes {
		if strings.EqualFold(mode.Name, value) || strings.EqualFold(mode.Identifier, value) {
			return mode, true
		}
	}
	return focusMode{}, false
}

// readFocusDB loads Assertions.json into a generic map so that everything we do
// not touch (invalidation history, header, unknown keys) is written back
// unchanged.
func readFocusDB() (map[string]interface{}, string, error) {
	path, err := focusFilePath("Assertions.json")
	if err != nil {
		return nil, "", err
	}

	db := map[string]interface{}{}
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return db, path, nil
		}
		return nil, path, err
	}
	if len(content) == 0 {
		return db, path, nil
	}
	if err := json.Unmarshal(content, &db); err != nil {
		return nil, path, fmt.Errorf("could not parse %s: %w", path, err)
	}
	return db, path, nil
}

// focusDataEntry returns data[0] of the Focus database, creating it if needed.
func focusDataEntry(db map[string]interface{}) map[string]interface{} {
	data, ok := db["data"].([]interface{})
	if !ok {
		data = []interface{}{}
	}
	if len(data) == 0 {
		data = append(data, map[string]interface{}{})
	}
	entry, ok := data[0].(map[string]interface{})
	if !ok {
		entry = map[string]interface{}{}
	}
	data[0] = entry
	db["data"] = data
	return entry
}

// writeFocusDB writes the database back, keeping the JSON pretty printed like
// macOS does.
func writeFocusDB(db map[string]interface{}, path string) error {
	header, ok := db["header"].(map[string]interface{})
	if !ok {
		header = map[string]interface{}{"version": 8}
		db["header"] = header
	}
	// The store date the sync manager compares against comes from this field,
	// so it has to move forward on every write. Leaving it stale makes macOS
	// log "Skipping sending store ... as it is the same as or earlier than the
	// previous" and the update only reaches other devices on a later sync pass.
	header["timestamp"] = focusTimestamp(time.Now())
	if _, ok := header["version"]; !ok {
		header["version"] = 8
	}
	content, err := json.MarshalIndent(db, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(content, '\n'), 0644)
}

// currentFocus returns the mode identifier of the active Focus and whether any
// Focus is active at all.
func currentFocus() (string, bool) {
	db, _, err := readFocusDB()
	if err != nil {
		log.Printf("Could not read Focus state: %v", err)
		return "", false
	}
	entry, ok := db["data"].([]interface{})
	if !ok || len(entry) == 0 {
		return "", false
	}
	first, ok := entry[0].(map[string]interface{})
	if !ok {
		return "", false
	}
	records, ok := first["storeAssertionRecords"].([]interface{})
	if !ok || len(records) == 0 {
		return "", false
	}
	record, ok := records[0].(map[string]interface{})
	if !ok {
		return "", false
	}
	details, ok := record["assertionDetails"].(map[string]interface{})
	if !ok {
		return "", false
	}
	identifier, _ := details["assertionDetailsModeIdentifier"].(string)
	if identifier == "" {
		return "", false
	}
	return identifier, true
}

// restartFocusDaemon makes donotdisturbd re-read the database. launchd's
// kickstart is the documented way to do this; killall is the fallback.
func restartFocusDaemon() error {
	target := fmt.Sprintf("gui/%d/com.apple.donotdisturbd", os.Getuid())
	if out, err := exec.Command("/bin/launchctl", "kickstart", "-k", target).CombinedOutput(); err == nil {
		return nil
	} else {
		log.Printf("launchctl kickstart %s failed: %v (%s)", target, err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("/usr/bin/killall", "donotdisturbd").CombinedOutput(); err != nil {
		return fmt.Errorf("could not restart donotdisturbd: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// localFocusDeviceID returns this Mac's Do Not Disturb device identifier. The
// system records it on assertions it creates itself (the local driving and
// sleeping triggers), so those records are used as the source of truth rather
// than hard coding a UUID.
func localFocusDeviceID(entry map[string]interface{}) string {
	for _, key := range []string{"storeInvalidationRecords", "storeAssertionRecords"} {
		records, _ := entry[key].([]interface{})
		for _, item := range records {
			wrapper, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			assertion, ok := wrapper["invalidationAssertion"].(map[string]interface{})
			if !ok {
				assertion = wrapper
			}
			source, ok := assertion["assertionSource"].(map[string]interface{})
			if !ok {
				continue
			}
			client, _ := source["assertionClientIdentifier"].(string)
			if !strings.HasPrefix(client, "com.apple.donotdisturb.trigger.") &&
				!strings.HasPrefix(client, "com.apple.donotdisturb.private.") {
				continue
			}
			if id, _ := source["assertionSourceDeviceIdentifier"].(string); id != "" {
				return id
			}
		}
	}
	return ""
}

// invalidateActiveAssertions moves every active assertion into the invalidation
// history and records an invalidation request, exactly like macOS does when the
// user turns a Focus off. The sync engine only pushes changes that exist as
// records, so without this an empty assertion list is invisible to other
// devices and the "off" never leaves this Mac.
func invalidateActiveAssertions(entry map[string]interface{}, reason, deviceID string) error {
	records, _ := entry["storeAssertionRecords"].([]interface{})
	if len(records) == 0 {
		return nil
	}
	now := focusTimestamp(time.Now())

	invalidations, _ := entry["storeInvalidationRecords"].([]interface{})
	for _, item := range records {
		record, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		source := map[string]interface{}{"assertionClientIdentifier": focusClientIdentifier}
		if deviceID != "" {
			source["assertionSourceDeviceIdentifier"] = deviceID
		}
		invalidations = append(invalidations, map[string]interface{}{
			"invalidationAssertion":     record,
			"invalidationDateTimestamp": now,
			"invalidationReason":        reason,
			"invalidationSource":        source,
		})
	}
	if len(invalidations) > focusHistoryLimit {
		invalidations = invalidations[len(invalidations)-focusHistoryLimit:]
	}
	entry["storeInvalidationRecords"] = invalidations

	requestUUID, err := newUUIDv4()
	if err != nil {
		return err
	}
	requests, _ := entry["storeInvalidationRequestRecords"].([]interface{})
	requests = append(requests, map[string]interface{}{
		"invalidationRequestDateTimestamp": now,
		"invalidationRequestPredicate":     map[string]interface{}{"invalidationPredicateType": "any"},
		"invalidationRequestReason":        reason,
		"invalidationRequestSource":        map[string]interface{}{"assertionClientIdentifier": focusClientIdentifier},
		"invalidationRequestUUID":          requestUUID,
	})
	if len(requests) > focusHistoryLimit {
		requests = requests[len(requests)-focusHistoryLimit:]
	}
	entry["storeInvalidationRequestRecords"] = requests
	return nil
}

// setFocus turns the given Focus mode on and verifies that macOS kept it.
func setFocus(modeIdentifier string) error {
	db, path, err := readFocusDB()
	if err != nil {
		return err
	}

	uuid, err := newUUIDv4()
	if err != nil {
		return err
	}

	entry := focusDataEntry(db)
	deviceID := localFocusDeviceID(entry)

	source := map[string]interface{}{"assertionClientIdentifier": focusClientIdentifier}
	if deviceID != "" {
		source["assertionSourceDeviceIdentifier"] = deviceID
	}
	record := map[string]interface{}{
		"assertionDetails": map[string]interface{}{
			"assertionDetailsIdentifier":     focusClientIdentifier,
			"assertionDetailsModeIdentifier": modeIdentifier,
			"assertionDetailsReason":         "user-action",
		},
		"assertionSource":             source,
		"assertionStartDateTimestamp": focusTimestamp(time.Now()),
		"assertionUUID":               uuid,
	}

	// Switching from one mode to another replaces the old assertion, so record
	// the invalidation the same way macOS does.
	if err := invalidateActiveAssertions(entry, "user-changed-state", deviceID); err != nil {
		return err
	}
	entry["storeAssertionRecords"] = []interface{}{record}

	if err := writeFocusDB(db, path); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := restartFocusDaemon(); err != nil {
		return err
	}

	// donotdisturbd rewrites the file after it starts and drops assertions for
	// modes this Mac does not have configured, so read the state back instead of
	// trusting the write.
	time.Sleep(900 * time.Millisecond)
	if active, ok := currentFocus(); ok && active == modeIdentifier {
		return nil
	} else if ok {
		return fmt.Errorf("macOS switched to %q instead of %q", active, modeIdentifier)
	}
	return fmt.Errorf("macOS did not accept focus mode %q - is it configured on this Mac?", modeIdentifier)
}

// clearFocus turns whatever Focus mode is active off and verifies it.
func clearFocus() error {
	db, path, err := readFocusDB()
	if err != nil {
		return err
	}

	entry := focusDataEntry(db)
	if err := invalidateActiveAssertions(entry, "user-changed-state", localFocusDeviceID(entry)); err != nil {
		return err
	}
	entry["storeAssertionRecords"] = []interface{}{}

	if err := writeFocusDB(db, path); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := restartFocusDaemon(); err != nil {
		return err
	}

	time.Sleep(900 * time.Millisecond)
	if identifier, ok := currentFocus(); ok {
		return fmt.Errorf("focus mode %q stayed active after being cleared", identifier)
	}
	return nil
}

// focusModeName maps a mode identifier to the name Home Assistant shows.
func focusModeName(modes []focusMode, identifier string) string {
	for _, mode := range modes {
		if strings.EqualFold(mode.Identifier, identifier) {
			return mode.Name
		}
	}
	return identifier
}

// rememberFocusMode records the mode we last switched on so the switch can turn
// it back on.
func rememberFocusMode(identifier string) {
	focusStateMutex.Lock()
	defer focusStateMutex.Unlock()
	focusLastModeID = identifier
}

func lastFocusMode() string {
	focusStateMutex.Lock()
	defer focusStateMutex.Unlock()
	return focusLastModeID
}

// updateFocusState publishes the current Focus state, both for the select
// (mode name, or "None") and for the switch (ON/OFF).
func (app *Application) updateFocusState(client mqtt.Client) {
	modes := readFocusModes()
	if len(modes) == 0 {
		return
	}

	option := focusOffSentinel
	active := "OFF"
	if identifier, ok := currentFocus(); ok {
		option = focusModeName(modes, identifier)
		active = "ON"
		rememberFocusMode(identifier)
	}

	state := option + "|" + active
	focusStateMutex.Lock()
	unchanged := focusLastPublish == state
	focusLastPublish = state
	focusStateMutex.Unlock()
	if unchanged {
		return
	}

	client.Publish(app.getTopicPrefix()+"/status/focus", 0, true, option)
	client.Publish(app.getTopicPrefix()+"/status/focus_active", 0, true, active)
	log.Printf("Focus state: %s (%s)", option, active)
}

// handleFocusCommand handles the Focus select: the payload is either the name
// of a configured mode or its mode identifier.
func (app *Application) handleFocusCommand(client mqtt.Client, topic, payload string) bool {
	if topic != app.getTopicPrefix()+"/command/focus" {
		return false
	}

	modes := readFocusModes()
	if len(modes) == 0 {
		log.Printf("Focus command received but no Focus modes are configured on this Mac")
		return true
	}

	payload = strings.TrimSpace(payload)
	if payload == focusOffSentinel || strings.EqualFold(payload, focusOffOption) || strings.EqualFold(payload, "disable") {
		if err := clearFocus(); err != nil {
			log.Printf("Could not turn Focus off: %v", err)
		} else {
			log.Printf("Focus turned off")
		}
		app.updateFocusState(client)
		return true
	}

	mode, ok := resolveFocusMode(modes, payload)
	if !ok {
		log.Printf("Unknown focus mode %q, ignoring (configured modes: %s)", payload, formatFocusModes(modes))
		app.updateFocusState(client)
		return true
	}

	if err := setFocus(mode.Identifier); err != nil {
		log.Printf("Could not enable focus mode %q: %v", mode.Name, err)
		app.updateFocusState(client)
		return true
	}

	rememberFocusMode(mode.Identifier)
	log.Printf("Enabled focus mode %q", mode.Name)
	app.updateFocusState(client)
	return true
}

// handleFocusSwitchCommand handles the Focus switch: ON re-enables the last mode
// used (Do Not Disturb when there is none), OFF clears the active Focus.
func (app *Application) handleFocusSwitchCommand(client mqtt.Client, topic, payload string) bool {
	if topic != app.getTopicPrefix()+"/command/focus_switch" {
		return false
	}

	switch strings.ToLower(strings.TrimSpace(payload)) {
	case "on", "true", "1":
		modes := readFocusModes()
		if len(modes) == 0 {
			log.Printf("Focus switch received but no Focus modes are configured on this Mac")
			return true
		}
		mode, ok := resolveFocusMode(modes, lastFocusMode())
		if !ok {
			mode = modes[0]
			for _, candidate := range modes {
				if candidate.Identifier == "com.apple.donotdisturb.mode.default" {
					mode = candidate
				}
			}
		}
		if err := setFocus(mode.Identifier); err != nil {
			log.Printf("Could not enable focus mode %q: %v", mode.Name, err)
		} else {
			rememberFocusMode(mode.Identifier)
			log.Printf("Enabled focus mode %q", mode.Name)
		}
	case "off", "false", "0":
		if err := clearFocus(); err != nil {
			log.Printf("Could not turn Focus off: %v", err)
		} else {
			log.Printf("Focus turned off")
		}
	default:
		log.Printf("Unknown focus switch payload %q", payload)
	}

	app.updateFocusState(client)
	return true
}

func formatFocusModes(modes []focusMode) string {
	names := make([]string, 0, len(modes))
	for _, mode := range modes {
		names = append(names, mode.Name)
	}
	return strings.Join(names, ", ")
}
