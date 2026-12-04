package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Edit sets a dotted YAML key to an explicit value. OnlyIfPrefix, when set,
// limits the edit to an existing string on disk beginning with that prefix.
type Edit struct {
	Key          string
	Value        any
	OnlyIfPrefix string
}

// Save applies only the requested edits; it never persists the loaded Config.
func (config *Config) Save(edits ...Edit) error {
	path := config.ConfigPath
	if path == "" {
		return errors.New("no config file path set")
	}
	if filepath.Base(path) == filepath.Base(LastGoodPath(path)) {
		return errors.New("cannot save a last-good config snapshot; repair the primary config file first")
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
	default:
		return errors.New("config edits require a YAML file (.yaml or .yml)")
	}

	info, err := os.Lstat(path)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolve config symlink: %w", err)
		}
		if filepath.Base(path) == filepath.Base(LastGoodPath(path)) {
			return errors.New("cannot save a last-good config snapshot; repair the primary config file first")
		}
		info, err = os.Stat(path)
	}
	mode := os.FileMode(0o600)
	var original []byte
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if !info.Mode().IsRegular() {
			return errors.New("config must be a regular file")
		}
		mode = info.Mode().Perm()
		original, err = os.ReadFile(path)
		if err != nil {
			return err
		}
	}
	updated, err := editYAML(original, edits)
	if err != nil || bytes.Equal(original, updated) {
		return err
	}
	return replaceConfigFile(path, mode, bytes.NewReader(updated))
}

func decodeYAML(data []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	document := &yaml.Node{}
	if err := decoder.Decode(document); errors.Is(err, io.EOF) {
		return document, nil
	} else if err != nil {
		return nil, err
	}
	if err := decoder.Decode(&yaml.Node{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("config must contain exactly one YAML document")
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("config document must be a YAML mapping")
	}
	return document, nil
}

func editYAML(original []byte, edits []Edit) ([]byte, error) {
	document, err := decodeYAML(original)
	if err != nil {
		return nil, fmt.Errorf("read YAML config: %w", err)
	}
	empty := len(document.Content) == 0
	if empty {
		document.Kind = yaml.DocumentNode
		document.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	lines := strings.Split(string(original), "\n")
	exact, changed := true, false
	for _, edit := range edits {
		parts := strings.Split(edit.Key, ".")
		if edit.OnlyIfPrefix != "" {
			var contents map[string]any
			if err := document.Decode(&contents); err != nil {
				return nil, fmt.Errorf("read existing value of %s: %w", edit.Key, err)
			}
			var value any = contents
			for _, part := range parts {
				mapping, _ := value.(map[string]any)
				value = nil
				for key, entry := range mapping {
					if strings.EqualFold(key, part) {
						value = entry
						break
					}
				}
			}
			text, _ := value.(string)
			if !strings.HasPrefix(strings.TrimSpace(text), edit.OnlyIfPrefix) {
				continue
			}
		}

		parent := document.Content[0]
		for index, part := range parts {
			if part == "" || parent.Kind != yaml.MappingNode || parent.Anchor != "" {
				return nil, fmt.Errorf("cannot edit %s through a non-mapping or anchored YAML value", edit.Key)
			}
			child, err := yamlChild(parent, part)
			if err != nil {
				return nil, err
			}
			if child == nil {
				child = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				parent.Content = append(parent.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: part}, child)
			}
			if index < len(parts)-1 {
				parent = child
				continue
			}

			var replacement yaml.Node
			if err := replacement.Encode(edit.Value); err != nil {
				return nil, fmt.Errorf("encode edit for %s: %w", edit.Key, err)
			}
			if child.Kind == yaml.ScalarNode && replacement.Kind == yaml.ScalarNode && child.Tag == replacement.Tag && child.Value == replacement.Value {
				break
			}
			if child.Anchor != "" || child.Kind == yaml.AliasNode || (child.Kind != yaml.ScalarNode && child.Line != 0) {
				return nil, fmt.Errorf("refusing to replace a YAML collection or reference at %s", edit.Key)
			}
			if edit.OnlyIfPrefix != "" && child.Line == 0 {
				return nil, fmt.Errorf("refusing to clear an inherited credential at %s; remove it from its YAML source", edit.Key)
			}
			if child.Tag == "!!str" && replacement.Tag == "!!str" && (child.Style == yaml.DoubleQuotedStyle || child.Style == yaml.SingleQuotedStyle) {
				replacement.Style = child.Style
			}
			changed = true
			exact = exact && replaceScalarLine(lines, child, &replacement)
			replacement.HeadComment, replacement.LineComment, replacement.FootComment = child.HeadComment, child.LineComment, child.FootComment
			*child = replacement
		}
	}
	if !changed {
		return original, nil
	}
	if exact {
		candidate := []byte(strings.Join(lines, "\n"))
		if roundTrip, err := decodeYAML(candidate); err == nil && sameYAML(document, roundTrip) {
			return candidate, nil
		}
	}

	var output bytes.Buffer
	if empty && len(original) != 0 {
		output.Write(original)
		if original[len(original)-1] != '\n' {
			output.WriteByte('\n')
		}
	}
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(document); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	roundTrip, err := decodeYAML(output.Bytes())
	if err != nil || !sameYAML(document, roundTrip) || (!empty && !reflect.DeepEqual(yamlComments(document), yamlComments(roundTrip))) {
		return nil, errors.New("YAML edit would change unrelated content; edit the config file manually")
	}
	return output.Bytes(), nil
}

func yamlChild(mapping *yaml.Node, key string) (*yaml.Node, error) {
	var found *yaml.Node
	for index := 0; index < len(mapping.Content); index += 2 {
		field := mapping.Content[index]
		if field.Kind == yaml.ScalarNode && field.Tag == "!!str" && strings.EqualFold(field.Value, key) {
			if found != nil {
				return nil, fmt.Errorf("ambiguous YAML config key %s", key)
			}
			found = mapping.Content[index+1]
		}
	}
	return found, nil
}

// Single-line scalar edits can keep the source formatting byte for byte.
func replaceScalarLine(lines []string, original, replacement *yaml.Node) bool {
	if original.Kind != yaml.ScalarNode || replacement.Kind != yaml.ScalarNode || original.Line < 1 || original.Line > len(lines) || original.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return false
	}
	line := lines[original.Line-1]
	start := 0
	for column := 1; column < original.Column && start < len(line); column++ {
		_, size := utf8.DecodeRuneInString(line[start:])
		start += size
	}
	end := len(line)
	if original.LineComment != "" {
		end = strings.LastIndex(line, original.LineComment)
	}
	if end <= start {
		return false
	}
	end = start + len(strings.TrimRight(line[start:end], " \t\r"))
	var oldScalar yaml.Node
	if err := yaml.Unmarshal([]byte(line[start:end]), &oldScalar); err != nil || len(oldScalar.Content) != 1 || !sameYAML(original, oldScalar.Content[0]) {
		return false
	}
	encoded, err := yaml.Marshal(replacement)
	if err != nil {
		return false
	}
	value := strings.TrimSuffix(string(encoded), "\n")
	if strings.Contains(value, "\n") {
		return false
	}
	lines[original.Line-1] = line[:start] + value + line[end:]
	return true
}

func sameYAML(left, right *yaml.Node) bool {
	if left.Kind != right.Kind || left.Tag != right.Tag || left.Value != right.Value || left.Anchor != right.Anchor || len(left.Content) != len(right.Content) {
		return false
	}
	for index := range left.Content {
		if !sameYAML(left.Content[index], right.Content[index]) {
			return false
		}
	}
	return true
}

func yamlComments(root *yaml.Node) map[string]int {
	comments := make(map[string]int)
	var visit func(*yaml.Node)
	visit = func(node *yaml.Node) {
		for _, text := range []string{node.HeadComment, node.LineComment, node.FootComment} {
			for _, line := range strings.Split(text, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					comments[line]++
				}
			}
		}
		for _, child := range node.Content {
			visit(child)
		}
	}
	visit(root)
	return comments
}

func replaceConfigFile(path string, mode os.FileMode, source io.Reader) error {
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()

	temp, err := os.CreateTemp(directory.Name(), ".config-edit-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if _, err := io.Copy(temp, source); err != nil {
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("config replaced, but could not sync its directory: %w", err)
	}
	return nil
}
