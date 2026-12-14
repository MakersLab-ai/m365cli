package graphbackend_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNoMailDeletePathInSource is the static half of the "never delete mail"
// rule (the fake mailbox in folders_test.go is the runtime half). No production
// code may name permanentDelete, and the only DELETE the Graph client issues
// for a mailbox is on calendar events. "Delete" for mail is a move to
// deleteditems, nothing else.
func TestNoMailDeletePathInSource(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	deleteCall := regexp.MustCompile(`DeleteForMailbox\(\s*ctx\s*,\s*\w+\s*,\s*"([^"]*)"`)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == ".claude" || d.Name() == "bin") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		s := string(src)
		if strings.Contains(strings.ToLower(s), "permanentdelete") {
			t.Errorf("%s mentions permanentDelete — mail must never be purged", path)
		}
		for _, m := range deleteCall.FindAllStringSubmatch(s, -1) {
			if m[1] != "events/" {
				t.Errorf("%s: DeleteForMailbox on %q — only calendar events may be deleted", path, m[1])
			}
		}
		if n := strings.Count(s, "DeleteForMailbox("); n > 0 && !strings.HasSuffix(path, filepath.Join("internal", "graph", "graph.go")) {
			if got := len(deleteCall.FindAllString(s, -1)); got != n {
				t.Errorf("%s: DeleteForMailbox call that the guard cannot read — keep the suffix a literal", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
