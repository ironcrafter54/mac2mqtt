package main

import "testing"

func TestIsValidDiscoveryNodeID(t *testing.T) {
	valid := []string{"mac2mqtt", "mac2mqtt-2", "mac_2", "A", "0"}
	invalid := []string{"", "users-MacBook-Pro.local", "mac 2mqtt", "mac2mqtt/1", "mac2mqtt+1", "maç"}

	for _, id := range valid {
		if !isValidDiscoveryNodeID(id) {
			t.Errorf("isValidDiscoveryNodeID(%q) = false, want true", id)
		}
	}
	for _, id := range invalid {
		if isValidDiscoveryNodeID(id) {
			t.Errorf("isValidDiscoveryNodeID(%q) = true, want false", id)
		}
	}
}

func TestIsValidTopicPrefix(t *testing.T) {
	valid := []string{"homeassistant", "iot/MyMac", "home/assistant/2"}
	invalid := []string{"", "/iot", "iot/", "a//b", "iot +x", "iot#", "iot/+", "iot/+x", "$SYS"}

	for _, prefix := range valid {
		if !isValidTopicPrefix(prefix) {
			t.Errorf("isValidTopicPrefix(%q) = false, want true", prefix)
		}
	}
	for _, prefix := range invalid {
		if isValidTopicPrefix(prefix) {
			t.Errorf("isValidTopicPrefix(%q) = true, want false", prefix)
		}
	}
}
