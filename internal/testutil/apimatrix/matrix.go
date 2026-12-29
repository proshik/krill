// Package apimatrix reads the same Markdown inventory for the server and CLI tests.
package apimatrix

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

type Document struct {
	Path, Text string
	Rows       []Row
}

type Row struct {
	Line  int
	Cells []string
}

func Read(repo fs.FS) ([]Document, error) {
	const base = "docs/internals/"
	const index = base + "agent-api-coverage.md"
	data, err := fs.ReadFile(repo, index)
	if err != nil {
		return nil, err
	}
	docs := []Document{{Path: index, Text: string(data)}}
	links := regexp.MustCompile(`(?m)^- \[[^\]\n]+\]\((agent-api/[a-z0-9-]+\.md)\)\r?$`)
	seen := map[string]bool{}
	for _, match := range links.FindAllStringSubmatch(string(data), -1) {
		path := base + match[1]
		if seen[path] {
			return nil, fmt.Errorf("duplicate matrix link: %s", path)
		}
		seen[path] = true
		body, err := fs.ReadFile(repo, path)
		if err != nil {
			return nil, err
		}
		docs = append(docs, Document{Path: path, Text: string(body)})
	}
	files, err := fs.ReadDir(repo, base+"agent-api")
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if strings.HasSuffix(file.Name(), ".md") && !seen[base+"agent-api/"+file.Name()] {
			return nil, fmt.Errorf("unlinked matrix fragment: %s", file.Name())
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("empty matrix index: %s", index)
	}
	actions := map[string]string{}
	entries := map[[5]string]string{}
	for i := range docs {
		doc := &docs[i]
		for j, line := range strings.Split(doc.Text, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "|---") || strings.HasPrefix(line, "| Action |") {
				continue
			}
			if doc.Path == index {
				return nil, fmt.Errorf("%s:%d: action belongs in a fragment, not the index", index, j+1)
			}
			cells := strings.Split(line, "|")
			if len(cells) != 10 {
				return nil, fmt.Errorf("%s:%d: expected eight columns", doc.Path, j+1)
			}
			for k := range cells {
				cells[k] = strings.TrimSpace(cells[k])
			}
			name := cells[1]
			if prev := actions[name]; prev != "" {
				return nil, fmt.Errorf("%s:%d: duplicate action %q (first in %s)", doc.Path, j+1, name, prev)
			}
			actions[name] = doc.Path
			// Stock and fixed Deploy intentionally share a path, not a contract.
			entry := [5]string{cells[2], cells[3], cells[4], cells[5], cells[7]}
			if prev := entries[entry]; prev != "" {
				return nil, fmt.Errorf("%s:%d: duplicate entry points for %q and %q", doc.Path, j+1, prev, name)
			}
			entries[entry] = name
			doc.Rows = append(doc.Rows, Row{j + 1, cells})
		}
		if doc.Path != index && len(doc.Rows) == 0 {
			return nil, fmt.Errorf("empty matrix fragment: %s", doc.Path)
		}
	}
	return docs, nil
}
