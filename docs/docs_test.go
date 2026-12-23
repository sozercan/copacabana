// Package docs checks what the Markdown files say against the code.
package docs

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const root = ".."

// read returns the repository's Markdown files by path, and everything else that's text.
func read(t *testing.T) (pages map[string]string, code map[string]string) {
	t.Helper()
	pages, code = map[string]string{}, map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == "bin" || name == ".keys" {
				return fs.SkipDir
			}
			return nil
		}
		into := code
		switch filepath.Ext(rel) {
		case ".md":
			into = pages
		case ".go", ".sh", ".yaml", ".yml", "", ".controller", ".worker":
		default:
			return nil
		}
		raw, err := os.ReadFile(path)
		into[rel] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	delete(code, "docs/docs_test.go")
	return pages, code
}

func exists(path string) bool {
	_, err := os.Stat(filepath.Join(root, path))
	return err == nil
}

var (
	link    = regexp.MustCompile(`\]\(([^)\s]*)\)|(?:src|href)="([^"]*)"`)
	heading = regexp.MustCompile(`(?m)^#+ (.*)$`)
	notSlug = regexp.MustCompile(`[^\p{L}\p{N}\- ]`)
)

func anchors(page string) (out []string) {
	for _, m := range heading.FindAllStringSubmatch(page, -1) {
		out = append(out, strings.ReplaceAll(notSlug.ReplaceAllString(strings.ToLower(m[1]), ""), " ", "-"))
	}
	return out
}

func TestLinks(t *testing.T) {
	pages, code := read(t)
	for path, text := range pages {
		for _, m := range link.FindAllStringSubmatch(text, -1) {
			target, anchor, _ := strings.Cut(m[1]+m[2], "#")
			if strings.Contains(target, "://") {
				continue
			}
			to := path
			if target != "" {
				to = filepath.Join(filepath.Dir(path), target)
			}
			if !exists(to) {
				t.Errorf("%s links to %s, which doesn't exist", path, to)
			} else if anchor != "" && !slices.Contains(anchors(pages[to]), anchor) {
				t.Errorf("%s links to #%s, which %s doesn't have", path, anchor, to)
			}
		}
	}
	for path, text := range code {
		for _, page := range regexp.MustCompile(`\bdocs/[\w-]+\.md`).FindAllString(text, -1) {
			if !exists(page) {
				t.Errorf("%s refers to %s, which doesn't exist", path, page)
			}
		}
	}
}

// Every label, metric, flag, resource, file and make target a page names has to be there.
func TestNamesExist(t *testing.T) {
	pages, code := read(t)
	var all strings.Builder
	for _, text := range code {
		all.WriteString(text)
	}
	source := all.String()
	for _, check := range []struct {
		what, pattern string
		found         func(name string) bool
	}{
		{"label or annotation", `\bcopa\.sh/[a-z-]*[a-z]`, func(s string) bool { return strings.Contains(source, s) }},
		{"metric", `\bcopa_[a-z_]+`, func(s string) bool { return strings.Contains(source, `"`+s+`"`) }},
		{"resource", `\b(?:Patch|Swap|Source)[A-Z][a-z]+\b`, func(s string) bool { return strings.Contains(source, "type "+strings.TrimSuffix(s, "s")+" struct") }},
		{"file", `\b(?:hack|config|internal|cmd|demo)/[\w./-]*\w`, func(s string) bool { return exists(s) || strings.HasSuffix(s, ".gif") }}, // recordings are rendered, not committed
		{"make target", `\bmake [a-z]+\b`, func(s string) bool {
			return strings.Contains(code["Makefile"], "\n"+strings.TrimPrefix(s, "make ")+":")
		}},
	} {
		for path, text := range pages {
			for _, name := range regexp.MustCompile(check.pattern).FindAllString(text, -1) {
				if !check.found(name) {
					t.Errorf("%s: there's no %s %s", path, check.what, name)
				}
			}
		}
	}
}

// The table of deploy options has the defaults that hack/deploy.sh uses.
func TestDeployOptions(t *testing.T) {
	pages, code := read(t)
	script := code["hack/deploy.sh"]
	rows := regexp.MustCompile("(?m)^\\| (`[A-Z_`, ]+`) \\| ((?:`[^|]*`)?) *\\|").FindAllStringSubmatch(pages["docs/running.md"], -1)
	if len(rows) < 5 {
		t.Fatalf("found %d options in docs/running.md", len(rows))
	}
	for _, row := range rows {
		names, defaults := strings.Split(row[1], ", "), strings.Split(row[2], ", ")
		for i, name := range names {
			name, value := strings.Trim(name, "`"), strings.Trim(strings.TrimSpace(defaults[min(i, len(defaults)-1)]), "`")
			if !strings.Contains(script, "${"+name+":-"+value+"}") && (value != "" || !strings.Contains(script, "${"+name+":+")) {
				t.Errorf("hack/deploy.sh doesn't default %s to %q", name, value)
			}
		}
	}
}
