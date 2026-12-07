package laborunion

import (
	"os"
	"strings"
	"testing"
)

func readmeBlocks(t *testing.T) map[string][]string {
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("Failed to read README.md: %v", err)
	}

	blocks := make(map[string][]string)
	language := ""
	inside := false
	var lines []string

	for _, line := range strings.Split(string(raw), "\n") {
		fence, isFence := strings.CutPrefix(strings.TrimSpace(line), "```")

		switch {
		case isFence && !inside:
			inside, language, lines = true, fence, nil
		case isFence:
			inside = false
			blocks[language] = append(blocks[language], normalize(lines))
		case inside:
			lines = append(lines, line)
		}
	}

	return blocks
}

func normalize(lines []string) string {
	indent := -1
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if spaces := len(line) - len(strings.TrimLeft(line, " ")); indent < 0 || spaces < indent {
			indent = spaces
		}
	}

	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			lines[i] = ""
			continue
		}

		line = line[indent:]
		body := strings.TrimLeft(line, " ")
		lines[i] = strings.Repeat("\t", (len(line)-len(body))/4) + body
	}

	return strings.Join(lines, "\n")
}

func dedent(source string) string {
	lines := strings.Split(source, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimPrefix(line, "\t")
	}
	return strings.Join(lines, "\n")
}

func Test_READMEMatchesExamples(t *testing.T) {
	examples, err := os.ReadFile("example_test.go")
	if err != nil {
		t.Fatalf("Failed to read example_test.go: %v", err)
	}
	library, err := os.ReadFile("source.go")
	if err != nil {
		t.Fatalf("Failed to read source.go: %v", err)
	}

	sources := []string{string(examples), dedent(string(examples)), string(library)}

	found := func(block string) bool {
		for _, source := range sources {
			if strings.Contains(source, block) {
				return true
			}
		}
		return false
	}

	blocks := readmeBlocks(t)

	for _, block := range blocks["go"] {
		if _, body, isProgram := strings.Cut(block, "func main() {\n"); isProgram {
			block = dedent(strings.TrimSuffix(body, "\n}"))
		}
		if !found(block) {
			t.Errorf("README code block is not in example_test.go:\n%v", block)
		}
	}

	for _, block := range blocks[""] {
		output := "// " + strings.ReplaceAll(block, "\n", "\n// ")
		if !found(output) {
			t.Errorf("README output block is not in example_test.go:\n%v", block)
		}
	}

	if len(blocks["go"]) < 20 || len(blocks[""]) < 15 {
		t.Errorf("Expected to find the README's code and output blocks. Got: %v and %v", len(blocks["go"]), len(blocks[""]))
	}
}
