package config

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ErrLayout means the file can't be edited in place without disturbing how
// it is written; the change has to be made by hand.
var ErrLayout = errors.New("the runners list is written in a way ghsr can't edit")

// AddRunner returns the config file data with r appended to its runners.
// Only the new pool's lines are added: the rest of the file, comments and
// layout included, stays byte for byte the same.
func AddRunner(data []byte, r Runner) ([]byte, error) {
	before, err := Parse(data)
	if err != nil {
		return nil, err
	}
	l, err := findRunners(data)
	if err != nil {
		return nil, err
	}
	block, err := RunnerYAML(r)
	if err != nil {
		return nil, err
	}
	last := len(l.starts) - 1
	end := l.contentEnd(l.starts[last])
	var add []string
	if !strings.HasSuffix(l.lines[end-1], "\n") {
		add = append(add, "\n")
	}
	// Separate pools the way the file already does.
	if head := l.head(l.starts[last]); last > 0 && blank(l.lines[head-1]) {
		add = append(add, "\n")
	}
	for line := range strings.Lines(block) {
		add = append(add, strings.Repeat(" ", l.dash)+line)
	}
	if strings.HasSuffix(l.lines[0], "\r\n") {
		for i := range add {
			add[i] = strings.TrimSuffix(add[i], "\n") + "\r\n"
		}
	}
	out := []byte(strings.Join(slices.Insert(slices.Clone(l.lines), end, add...), ""))

	after, err := Parse(out)
	if err != nil {
		return nil, err
	}
	n := len(before.Runners)
	if len(after.Runners) != n+1 || after.Runners[n].Name != r.Name {
		return nil, ErrLayout
	}
	return out, sameExcept(before, after, before.Runners, after.Runners[:n])
}

// RemoveRunner returns the config file data without the pool called name,
// and the lines it removed: the pool and the comment directly above it. The
// comment above the first pool stays, since it may be about the whole list.
func RemoveRunner(data []byte, name string) (out, removed []byte, err error) {
	before, err := Parse(data)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(before.Runners, func(r Runner) bool { return r.Name == name })
	if i < 0 {
		return nil, nil, fmt.Errorf("no runner named %q", name)
	}
	if len(before.Runners) == 1 {
		return nil, nil, fmt.Errorf("%q is the only runner, and a config needs at least one", name)
	}
	l, err := findRunners(data)
	if err != nil {
		return nil, nil, err
	}
	start, end := l.starts[i], l.contentEnd(l.starts[i])
	if i > 0 {
		start = l.head(start)
	}
	removed = []byte(strings.Join(l.lines[start:end], ""))
	// Don't leave two blank lines where the pool was, or any at the end.
	for end < len(l.lines) && blank(l.lines[end]) && (blank(l.lines[start-1]) || i == 0 && !isComment(l.lines[start-1])) {
		end++
	}
	for end == len(l.lines) && blank(l.lines[start-1]) {
		start--
	}
	out = []byte(strings.Join(slices.Delete(slices.Clone(l.lines), start, end), ""))

	after, err := Parse(out)
	if err != nil {
		return nil, nil, fmt.Errorf("the config would no longer be valid without %q: %w", name, err)
	}
	return out, removed, sameExcept(before, after, slices.Delete(slices.Clone(before.Runners), i, i+1), after.Runners)
}

// sameExcept checks an edit changed nothing but the runners it meant to.
func sameExcept(before, after *Config, want, got []Runner) error {
	b, a := *before, *after
	b.Runners, a.Runners = nil, nil
	if !reflect.DeepEqual(b, a) || !reflect.DeepEqual(want, got) {
		return ErrLayout
	}
	return nil
}

// RunnerYAML renders the settings of r that identify a pool as an item of
// the runners list. Resources are left to their defaults.
func RunnerYAML(r Runner) (string, error) {
	b, err := yaml.Marshal(struct {
		Name           string   `yaml:"name"`
		Repository     string   `yaml:"repository,omitempty"`
		Organization   string   `yaml:"organization,omitempty"`
		RunnerGroup    string   `yaml:"runner_group,omitempty"`
		InstallationID int64    `yaml:"installation_id,omitempty"`
		Labels         []string `yaml:"labels,flow"`
		Count          int      `yaml:"count"`
	}{r.Name, r.Repository, r.Organization, r.RunnerGroup, r.InstallationID, r.Labels, r.Count})
	if err != nil {
		return "", err
	}
	return "- " + strings.ReplaceAll(strings.TrimSuffix(string(b), "\n"), "\n", "\n  ") + "\n", nil
}

// runnerLines is where the runners list sits in the file's text.
type runnerLines struct {
	lines  []string // with their line endings
	dash   int      // indentation of each item's "-"
	starts []int    // index of each item's "-" line
}

func findRunners(data []byte) (*runnerLines, error) {
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&doc); err != nil {
		return nil, err
	}
	var seq *yaml.Node
	if len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		top := doc.Content[0].Content
		for i := 0; i+1 < len(top); i += 2 {
			if top[i].Value == "runners" {
				seq = top[i+1]
			}
		}
	}
	if seq == nil || seq.Kind != yaml.SequenceNode || seq.Style&yaml.FlowStyle != 0 || len(seq.Content) == 0 {
		return nil, ErrLayout
	}
	l := &runnerLines{lines: slices.Collect(strings.Lines(string(data))), dash: -1}
	for _, item := range seq.Content {
		// The item's first key can be on a line below its "-".
		i := item.Line - 1
		for i > 0 && !isDash(l.lines[i]) {
			i--
		}
		if l.dash < 0 {
			l.dash = indent(l.lines[i])
		}
		if i == 0 || indent(l.lines[i]) != l.dash || len(l.starts) > 0 && i <= l.starts[len(l.starts)-1] {
			return nil, ErrLayout
		}
		l.starts = append(l.starts, i)
	}
	return l, nil
}

// contentEnd returns the index after the last line of the item starting at
// start. Comments indented deeper than its "-" belong to it.
func (l *runnerLines) contentEnd(start int) int {
	end, own := start+1, true
	for i := start + 1; i < len(l.lines); i++ {
		switch line := l.lines[i]; {
		case blank(line):
		case isComment(line):
			own = own && indent(line) > l.dash
			if own {
				end = i + 1
			}
		case indent(line) <= l.dash:
			return end
		default:
			end, own = i+1, true
		}
	}
	return end
}

// head returns the index of the first line of the comment directly above
// the item starting at start, or start.
func (l *runnerLines) head(start int) int {
	for isComment(l.lines[start-1]) && indent(l.lines[start-1]) == l.dash {
		start--
	}
	return start
}

func indent(line string) int     { return len(line) - len(strings.TrimLeft(line, " ")) }
func blank(line string) bool     { return strings.TrimSpace(line) == "" }
func isComment(line string) bool { return strings.HasPrefix(strings.TrimSpace(line), "#") }
func isDash(line string) bool {
	t := strings.TrimSpace(line)
	return t == "-" || strings.HasPrefix(t, "- ")
}
