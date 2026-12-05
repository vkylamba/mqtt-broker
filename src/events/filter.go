package events

import (
	"fmt"
	"regexp"
	"strings"
)

func mqttFilterToRegex(filter string) (string, error) {
	if filter == "" {
		return "", fmt.Errorf("empty topic filter")
	}
	if strings.Count(filter, "#") > 1 || (strings.Contains(filter, "#") && filter != "#" && !strings.HasSuffix(filter, "/#")) {
		return "", fmt.Errorf("invalid topic filter %q", filter)
	}

	levels := strings.Split(filter, "/")
	var pattern strings.Builder
	pattern.WriteByte('^')
	for i, level := range levels {
		if level == "#" {
			if i == 0 {
				pattern.WriteString(".*")
			} else {
				pattern.WriteString("(/.*)?")
			}
			break
		}
		if level != "+" && strings.ContainsAny(level, "#+") {
			return "", fmt.Errorf("invalid topic filter %q", filter)
		}
		if i > 0 {
			pattern.WriteByte('/')
		}
		if level == "+" {
			pattern.WriteString("[^/]+")
			continue
		}
		pattern.WriteString(regexp.QuoteMeta(level))
	}
	pattern.WriteByte('$')
	return pattern.String(), nil
}
