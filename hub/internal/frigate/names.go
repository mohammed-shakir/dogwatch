// Package frigate knows the shape of Frigate's MQTT topics and messages and
// of the few API calls the hub makes. It holds no logic of its own.
package frigate

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Prefix is Frigate's default topic prefix, which the hub's config keeps.
const Prefix = "frigate"

// Frigate 0.18's topics directly under the prefix. A camera or zone with one
// of these names would share them.
var globalNames = []string{"available", "restart", "events", "tracked_object_update", "reviews",
	"triggers", "stats", "camera_activity", "audio_detections", "profile", "notifications", "onConnect"}

// Frigate's own rule for camera names.
var validName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// CheckCameraName reports whether name can be a Frigate camera without its
// topics clashing with Frigate's own.
func CheckCameraName(name string) error {
	if !validName.MatchString(name) {
		return errors.New("a camera key is letters, digits, dashes, and underscores, as in Frigate's config")
	}
	if slices.Contains(globalNames, name) {
		return errors.New("a camera key can't be one of Frigate's own topic names: " + strings.Join(globalNames, ", "))
	}
	return nil
}

// CheckStreamName reports whether name can be a go2rtc stream the hub asks
// for. go2rtc turns a stream name it doesn't know into a source and connects
// to it, so a name that could be a URL or a command never reaches it.
func CheckStreamName(name string) error {
	if !validName.MatchString(name) {
		return errors.New("a stream name is letters, digits, dashes, and underscores, as in go2rtc's config")
	}
	return nil
}
