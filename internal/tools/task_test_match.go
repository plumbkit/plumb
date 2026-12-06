package tools

import (
	"encoding/json"
	"path/filepath"
	"strings"
)

func isGoTest(argv []string) bool {
	if len(argv) < 2 || argv[1] != "test" {
		return false
	}
	exe := filepath.Base(argv[0])
	return exe == "go" || exe == "go.exe"
}

func hasGoTestFilter(argv []string, filter string) bool {
	if filter == "" || !isGoTest(argv) {
		return false
	}
	for i, arg := range argv {
		flag, value, equals := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if flag != "run" && flag != "test.run" || !strings.HasPrefix(arg, "-") {
			continue
		}
		if equals && value == filter || !equals && i+1 < len(argv) && argv[i+1] == filter {
			return true
		}
	}
	return false
}

// goTestNoMatches reads package verdicts before the output is capped. A
// package without test files is neutral, and any successful package with
// matching tests wins over all the packages that matched nothing.
func goTestNoMatches(output string) bool {
	sawPackage := false
	for line := range strings.Lines(output) {
		text := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(text, "{") {
			var event struct {
				Action string
				Test   string
				Output string
			}
			if json.Unmarshal([]byte(text), &event) != nil || event.Action != "output" || event.Test != "" {
				continue
			}
			text = strings.TrimRight(event.Output, "\r\n")
		}
		status, rest, ok := strings.Cut(text, "\t")
		_, verdict, packageLine := strings.Cut(rest, "\t")
		if !ok || !packageLine {
			continue
		}
		switch strings.TrimSpace(status) {
		case "ok":
			if !strings.HasSuffix(verdict, "[no tests to run]") {
				return false
			}
			sawPackage = true
		case "?":
			sawPackage = sawPackage || verdict == "[no test files]"
		}
	}
	return sawPackage
}
