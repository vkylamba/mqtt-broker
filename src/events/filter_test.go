package events

import "testing"

func TestMqttFilterToRegex(t *testing.T) {
	cases := []struct {
		filter string
		regex  string
	}{
		{filter: "#", regex: "^.*$"},
		{filter: "a/b", regex: "^a/b$"},
		{filter: "a/+/c", regex: "^a/[^/]+/c$"},
		{filter: "a/b/#", regex: "^a/b(/.*)?$"},
		{filter: "sensors/temp", regex: "^sensors/temp$"},
	}
	for _, tc := range cases {
		got, err := mqttFilterToRegex(tc.filter)
		if err != nil {
			t.Fatalf("%s: %v", tc.filter, err)
		}
		if got != tc.regex {
			t.Fatalf("%s: got %s want %s", tc.filter, got, tc.regex)
		}
	}

	if _, err := mqttFilterToRegex("a/#/b"); err == nil {
		t.Fatal("expected invalid filter")
	}
}
