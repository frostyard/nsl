package provisioning

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// SelectableKeys lists the top-level cloud-config keys that nsl can pass to cloud-init, in the order of docs/specs/provisioning.md.
var SelectableKeys = []string{"package_update", "package_upgrade", "packages", "write_files", "runcmd", "ca_certs", "apt", "yum_repos"}

var reservedKeys = []string{
	"users", "groups", "ssh_authorized_keys", "ssh_keys", "ssh_pwauth", "ssh_deletekeys",
	"network", "datasource", "datasource_list", "power_state",
}

// ValidateCloudConfig checks the size, encoding, header, YAML structure and
// duplicate keys, then checks the top-level keys, image support and value shapes.
func ValidateCloudConfig(data []byte, imageKeys []string) error {
	return validateCloudConfig(data, imageKeys, nil)
}

// validateCloudConfig is ValidateCloudConfig with an observer of each shape
// check, which tests use to count the work aliases cause; onScan is nil in
// production.
func validateCloudConfig(data []byte, imageKeys []string, onScan func(check string, node *yaml.Node)) error {
	if len(data) > 1<<20 {
		return errors.New("cloud-config: the file is larger than 1 MiB (1048576 bytes)")
	}
	if !utf8.Valid(data) {
		return errors.New("cloud-config: the file is not valid UTF-8")
	}
	firstLine, _, _ := bytes.Cut(data, []byte{'\n'})
	if !bytes.Equal(firstLine, []byte("#cloud-config")) {
		return errors.New(`cloud-config: the first line must be exactly "#cloud-config"`)
	}

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc, extra yaml.Node
	switch err := decoder.Decode(&doc); {
	case errors.Is(err, io.EOF):
		return errors.New("cloud-config: the file has no keys")
	case err != nil:
		return fmt.Errorf("cloud-config: invalid YAML: %w", err)
	}
	switch err := decoder.Decode(&extra); {
	case err == nil:
		return errors.New("cloud-config: the file must hold exactly 1 YAML document")
	case !errors.Is(err, io.EOF):
		return fmt.Errorf("cloud-config: invalid YAML: %w", err)
	}

	root := doc.Content[0]
	if isScalar(root, "!!null") {
		return errors.New("cloud-config: the file has no keys")
	}
	if root.Kind != yaml.MappingNode {
		return errors.New("cloud-config: the root must be a mapping of keys")
	}
	if err := checkDuplicateKeys(root); err != nil {
		return err
	}
	if len(root.Content) == 0 {
		return errors.New("cloud-config: the file has no keys")
	}

	for i := 0; i < len(root.Content); i += 2 {
		key := root.Content[i]
		// An unquoted << has the merge tag. Reject it as an unsupported key,
		// just like the quoted spelling, without applying any merge.
		mergeKey := key.Value == "<<" && isScalar(key, "!!merge")
		if !isScalar(key, "!!str") && !mergeKey {
			return fmt.Errorf("cloud-config: line %d: a top-level key must be a string", key.Line)
		}
		name := key.Value
		if slices.Contains(reservedKeys, name) {
			return fmt.Errorf("cloud-config: key %q is reserved by nsl", name)
		}
		if mergeKey || !slices.Contains(SelectableKeys, name) {
			return fmt.Errorf("cloud-config: key %q is not supported by nsl; supported keys: %s", name, strings.Join(SelectableKeys, ", "))
		}
		if !slices.Contains(imageKeys, name) {
			return fmt.Errorf("cloud-config: key %q is not supported by this image", name)
		}
	}

	checks := shapeChecks{
		stringLists:   make(map[*yaml.Node]bool),
		absolutePaths: make(map[*yaml.Node]bool),
		onScan:        onScan,
	}
	for i := 0; i < len(root.Content); i += 2 {
		if err := checks.checkShape(root.Content[i].Value, resolveAlias(root.Content[i+1])); err != nil {
			return err
		}
	}
	return nil
}

func isScalar(node *yaml.Node, tag string) bool {
	return node.Kind == yaml.ScalarNode && node.ShortTag() == tag
}

func checkDuplicateKeys(root *yaml.Node) error {
	if key := duplicateKey(root); key != nil {
		return fmt.Errorf("cloud-config: duplicate key %q at line %d", key.Value, key.Line)
	}
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if dup := nestedDuplicateKey(key); dup != nil {
			return fmt.Errorf("cloud-config: duplicate key %q at line %d", dup.Value, dup.Line)
		}
		if dup := nestedDuplicateKey(value); dup != nil {
			return fmt.Errorf("cloud-config: key %q: duplicate key %q at line %d", key.Value, dup.Value, dup.Line)
		}
	}
	return nil
}

func duplicateKey(mapping *yaml.Node) *yaml.Node {
	type scalarKey struct{ tag, value string }
	seen := make(map[scalarKey]struct{})
	for i := 0; i < len(mapping.Content); i += 2 {
		key := mapping.Content[i]
		if key.Kind != yaml.ScalarNode {
			continue
		}
		id := scalarKey{key.ShortTag(), key.Value}
		if _, ok := seen[id]; ok {
			return key
		}
		seen[id] = struct{}{}
	}
	return nil
}

func nestedDuplicateKey(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.MappingNode {
		if dup := duplicateKey(node); dup != nil {
			return dup
		}
	} else if node.Kind != yaml.SequenceNode {
		// In particular, do not follow an alias: its anchor is checked in place.
		return nil
	}
	for _, child := range node.Content {
		if dup := nestedDuplicateKey(child); dup != nil {
			return dup
		}
	}
	return nil
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

func isStringList(node *yaml.Node) bool {
	if node.Kind != yaml.SequenceNode {
		return false
	}
	for _, item := range node.Content {
		if !isScalar(resolveAlias(item), "!!str") {
			return false
		}
	}
	return true
}

func hasAbsolutePath(mapping *yaml.Node) bool {
	for i := 0; i < len(mapping.Content); i += 2 {
		key := mapping.Content[i]
		if isScalar(key, "!!str") && key.Value == "path" {
			path := resolveAlias(mapping.Content[i+1])
			return isScalar(path, "!!str") && strings.HasPrefix(path.Value, "/")
		}
	}
	return false
}

// shapeChecks caches scans of resolved nodes so aliases do not repeat the work.
type shapeChecks struct {
	stringLists   map[*yaml.Node]bool
	absolutePaths map[*yaml.Node]bool
	// onScan hears every node a check really scans, for tests that count the
	// work a file's aliases cause; nil in production.
	onScan func(check string, node *yaml.Node)
}

// cached reports the check's verdict for a resolved node, scanning it once.
func (checks shapeChecks) cached(check string, cache map[*yaml.Node]bool, node *yaml.Node, fn func(*yaml.Node) bool) bool {
	if valid, ok := cache[node]; ok {
		return valid
	}
	if checks.onScan != nil {
		checks.onScan(check, node)
	}
	valid := fn(node)
	cache[node] = valid
	return valid
}

func (checks shapeChecks) checkShape(key string, value *yaml.Node) error {
	switch key {
	case "package_update", "package_upgrade":
		if !isScalar(value, "!!bool") {
			return fmt.Errorf("cloud-config: key %q must be true or false", key)
		}
	case "packages":
		if value.Kind != yaml.SequenceNode {
			return errors.New(`cloud-config: key "packages" must be a list of package names or [name, version] pairs`)
		}
		for i, item := range value.Content {
			item = resolveAlias(item)
			if !isScalar(item, "!!str") && (len(item.Content) != 2 || !checks.cached("string list", checks.stringLists, item, isStringList)) {
				return fmt.Errorf(`cloud-config: key "packages": item %d must be a package name or a [name, version] pair`, i+1)
			}
		}
	case "write_files":
		if value.Kind != yaml.SequenceNode {
			return errors.New(`cloud-config: key "write_files" must be a list of files`)
		}
		for i, item := range value.Content {
			item = resolveAlias(item)
			if item.Kind != yaml.MappingNode {
				return fmt.Errorf(`cloud-config: key "write_files": item %d must be a mapping`, i+1)
			}
			if !checks.cached("absolute path", checks.absolutePaths, item, hasAbsolutePath) {
				return fmt.Errorf(`cloud-config: key "write_files": item %d: path must be an absolute path`, i+1)
			}
		}
	case "runcmd":
		if value.Kind != yaml.SequenceNode {
			return errors.New(`cloud-config: key "runcmd" must be a list of commands`)
		}
		for i, item := range value.Content {
			item = resolveAlias(item)
			if !isScalar(item, "!!str") && (len(item.Content) == 0 || !checks.cached("string list", checks.stringLists, item, isStringList)) {
				return fmt.Errorf(`cloud-config: key "runcmd": item %d must be a string or a list of strings`, i+1)
			}
		}
	case "ca_certs", "apt", "yum_repos":
		if value.Kind != yaml.MappingNode {
			return fmt.Errorf("cloud-config: key %q must be a mapping", key)
		}
	}
	return nil
}
