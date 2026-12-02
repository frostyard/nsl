package provisioning

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const (
	header           = "#cloud-config\n"
	noKeys           = "cloud-config: the file has no keys"
	headerError      = `cloud-config: the first line must be exactly "#cloud-config"`
	rootError        = "cloud-config: the root must be a mapping of keys"
	unsupportedKeys  = "; supported keys: package_update, package_upgrade, packages, write_files, runcmd, ca_certs, apt, yum_repos"
	packageItemError = `cloud-config: key "packages": item 1 must be a package name or a [name, version] pair`
	pathError        = `cloud-config: key "write_files": item 1: path must be an absolute path`
	commandItemError = `cloud-config: key "runcmd": item 1 must be a string or a list of strings`
)

func expectValidation(t *testing.T, data, want string, imageKeys []string) {
	t.Helper()
	err := ValidateCloudConfig([]byte(data), imageKeys)
	if want == "" {
		if err != nil {
			t.Fatalf("ValidateCloudConfig: %v", err)
		}
	} else if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("ValidateCloudConfig error = %v, want %q", err, want)
	}
}

func TestSelectableKeys(t *testing.T) {
	want := []string{"package_update", "package_upgrade", "packages", "write_files", "runcmd", "ca_certs", "apt", "yum_repos"}
	if !slices.Equal(SelectableKeys, want) {
		t.Fatalf("SelectableKeys = %q, want %q", SelectableKeys, want)
	}
}

func TestValidateCloudConfigSize(t *testing.T) {
	const limit = 1048576
	const prefix = header + "runcmd:\n- "
	atLimit := prefix + strings.Repeat("a", limit-len(prefix))
	for _, tc := range []struct {
		name string
		data string
		size int
		want string
	}{
		{"at limit", atLimit, limit, ""},
		{"one byte over", atLimit + "a", limit + 1, "cloud-config: the file is larger than 1 MiB (1048576 bytes)"},
		{"size before encoding", atLimit + "\xff", limit + 1, "cloud-config: the file is larger than 1 MiB (1048576 bytes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.data) != tc.size {
				t.Fatalf("len(data) = %d, want %d", len(tc.data), tc.size)
			}
			expectValidation(t, tc.data, tc.want, SelectableKeys)
		})
	}
}

func TestValidateCloudConfigFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"empty file", "", headerError},
		{"header without newline", "#cloud-config", noKeys},
		{"header with newline", header, noKeys},
		{"empty document", header + "---\n", noKeys},
		{"null document", header + "~\n", noKeys},
		{"empty mapping", header + "{}\n", noKeys},
		{"invalid UTF-8", header + "runcmd: [\"\xff\"]\n", "cloud-config: the file is not valid UTF-8"},
		{"encoding before header", "\xff", "cloud-config: the file is not valid UTF-8"},
		{"CRLF header", "#cloud-config\r\n", headerError},
		{"BOM", "\ufeff" + header, headerError},
		{"space in header", "# cloud-config\n", headerError},
		{"leading space", " " + header, headerError},
		{"trailing space", "#cloud-config \n", headerError},
		{"invalid YAML", header + "runcmd: *missing\n", "cloud-config: invalid YAML: yaml: unknown anchor 'missing' referenced"},
		{"list root", header + "- a\n", rootError},
		{"scalar root", header + "a\n", rootError},
		{"two documents before root check", header + "- a\n---\nruncmd: []\n", "cloud-config: the file must hold exactly 1 YAML document"},
		{"second document is null", header + "runcmd: []\n---\n", "cloud-config: the file must hold exactly 1 YAML document"},
		{"invalid second document", header + "runcmd: []\n---\nruncmd: *missing\n", "cloud-config: invalid YAML: yaml: unknown anchor 'missing' referenced"},
		{"one document with end marker", header + "runcmd: []\n...\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectValidation(t, tc.data, tc.want, SelectableKeys)
		})
	}
}

func TestValidateCloudConfigWrapsYAMLError(t *testing.T) {
	for _, body := range []string{"runcmd: *missing\n", "runcmd: []\n---\nruncmd: *missing\n"} {
		err := ValidateCloudConfig([]byte(header+body), SelectableKeys)
		underlying := errors.Unwrap(err)
		if underlying == nil || underlying.Error() != "yaml: unknown anchor 'missing' referenced" {
			t.Fatalf("unwrapped error for %q = %v; outer error = %v", body, underlying, err)
		}
	}
}

func TestValidateCloudConfigKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"top-level duplicate", "runcmd: []\n'runcmd': []\n", `cloud-config: duplicate key "runcmd" at line 3`},
		{"nested duplicate", "write_files:\n- path: /first\n  path: /second\n", `cloud-config: key "write_files": duplicate key "path" at line 4`},
		{"duplicate at anchor", "apt: &settings\n  self: *settings\n  key: first\n  key: second\nyum_repos: *settings\n", `cloud-config: key "apt": duplicate key "key" at line 5`},
		{"duplicate before reserved key", "users: []\napt: {key: first, key: second}\n", `cloud-config: key "apt": duplicate key "key" at line 3`},
		{"typed keys with the same value", "apt: {1: first, '1': second}\n", ""},
		{"complex nested keys are not compared", "apt: {? [one]: first, ? [one]: second}\n", ""},
		{"duplicate within a complex key", "? {name: one, name: two}\n: value\n", `cloud-config: duplicate key "name" at line 2`},
		{"non-string key", "1: a\n", "cloud-config: line 2: a top-level key must be a string"},
		{"complex top-level key", "? [runcmd]\n: []\n", "cloud-config: line 2: a top-level key must be a string"},
		{"unknown key", "bootcmd: []\n", `cloud-config: key "bootcmd" is not supported by nsl` + unsupportedKeys},
		{"merge key", "<<: {runcmd: []}\n", `cloud-config: key "<<" is not supported by nsl` + unsupportedKeys},
		{"quoted merge key", "'<<': {runcmd: []}\n", `cloud-config: key "<<" is not supported by nsl` + unsupportedKeys},
		{"key checks before shapes", "runcmd: false\nusers: []\n", `cloud-config: key "users" is reserved by nsl`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectValidation(t, header+tc.body, tc.want, SelectableKeys)
		})
	}

	const reservedError = ` is reserved by nsl`
	for _, key := range []string{
		"users", "groups", "ssh_authorized_keys", "ssh_keys", "ssh_pwauth", "ssh_deletekeys",
		"network", "datasource", "datasource_list", "power_state",
	} {
		t.Run(key, func(t *testing.T) {
			expectValidation(t, header+key+": null\n", `cloud-config: key "`+key+`"`+reservedError, SelectableKeys)
		})
	}
}

func TestValidateCloudConfigImageKeys(t *testing.T) {
	const unsupported = `cloud-config: key "runcmd" is not supported by this image`
	for _, tc := range []struct {
		name      string
		body      string
		imageKeys []string
		want      string
	}{
		{"supported subset", "runcmd: []\n", []string{"runcmd"}, ""},
		{"not in subset before shape check", "runcmd: false\n", []string{"packages"}, unsupported},
		{"image support before shapes", "runcmd: false\npackages: []\n", []string{"runcmd"}, `cloud-config: key "packages" is not supported by this image`},
		{"nil list", "runcmd: []\n", nil, unsupported},
		{"empty list", "runcmd: []\n", []string{}, unsupported},
		{"reserved before image support", "users: []\n", []string{}, `cloud-config: key "users" is reserved by nsl`},
		{"image cannot allow unknown key", "bootcmd: []\n", []string{"bootcmd"}, `cloud-config: key "bootcmd" is not supported by nsl` + unsupportedKeys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectValidation(t, header+tc.body, tc.want, tc.imageKeys)
		})
	}
}

func TestValidateCloudConfigShapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"update true", "package_update: true", ""},
		{"update string", `package_update: "yes"`, `cloud-config: key "package_update" must be true or false`},
		{"update null", "package_update: null", `cloud-config: key "package_update" must be true or false`},
		{"update yes", "package_update: yes", `cloud-config: key "package_update" must be true or false`},
		{"update on", "package_update: on", `cloud-config: key "package_update" must be true or false`},
		{"upgrade false", "package_upgrade: false", ""},
		{"upgrade number", "package_upgrade: 1", `cloud-config: key "package_upgrade" must be true or false`},
		{"package names", "packages: [git, make]", ""},
		{"version pairs", "packages: [[git, '1.2'], [make, '2']]", ""},
		{"three-element pair", "packages: [[git, '1.2', extra]]", packageItemError},
		{"one-element pair", "packages: [[git]]", packageItemError},
		{"number package", "packages: [1]", packageItemError},
		{"number version", "packages: [[git, 1]]", packageItemError},
		{"mapping package item", "packages: [{git: latest}]", packageItemError},
		{"packages mapping", "packages: {git: latest}", `cloud-config: key "packages" must be a list of package names or [name, version] pairs`},
		{"no packages", "packages: []", ""},
		{"file mapping", "write_files: [{path: /etc/example, content: hello}]", ""},
		{"files mapping", "write_files: {path: /etc/example}", `cloud-config: key "write_files" must be a list of files`},
		{"file item string", "write_files: [hello]", `cloud-config: key "write_files": item 1 must be a mapping`},
		{"missing path", "write_files: [{content: hello}]", pathError},
		{"merge key gives no path", "write_files: [{<<: {path: /x}}]", pathError},
		{"relative path", "write_files: [{path: etc/example}]", pathError},
		{"numeric path", "write_files: [{path: 1}]", pathError},
		{"no files", "write_files: []", ""},
		{"command strings", "runcmd: [echo hello, whoami]", ""},
		{"command argument lists", "runcmd: [[echo, hello], [whoami]]", ""},
		{"empty command list item", "runcmd: [[]]", commandItemError},
		{"number command", "runcmd: [1]", commandItemError},
		{"number command argument", "runcmd: [[echo, 1]]", commandItemError},
		{"mapping command item", "runcmd: [{echo: hello}]", commandItemError},
		{"bad second command", "runcmd: [echo, false]", `cloud-config: key "runcmd": item 2 must be a string or a list of strings`},
		{"commands mapping", "runcmd: {echo: hello}", `cloud-config: key "runcmd" must be a list of commands`},
		{"shape checks in file order", "runcmd: false\npackage_update: 1", `cloud-config: key "runcmd" must be a list of commands`},
		{"no commands", "runcmd: []", ""},
		{"CA certificates mapping", "ca_certs: {trusted: [example]}", ""},
		{"CA certificates list", "ca_certs: []", `cloud-config: key "ca_certs" must be a mapping`},
		{"apt mapping", "apt: {sources: {}}", ""},
		{"apt list", "apt: []", `cloud-config: key "apt" must be a mapping`},
		{"yum repos mapping", "yum_repos: {example: {}}", ""},
		{"yum repos list", "yum_repos: []", `cloud-config: key "yum_repos" must be a mapping`},
		{"mapping null", "apt: null", `cloud-config: key "apt" must be a mapping`},
		{"list null", "write_files: null", `cloud-config: key "write_files" must be a list of files`},
		{"alias to a list", "packages: &names [echo, hello]\nruncmd: *names", ""},
		{"runcmd alias item", "runcmd: [&c echo, *c, [*c, hi]]", ""},
		{"list and scalar alias items", "packages: [&name git, &pair [*name, '1'], *pair]", ""},
		{"file item and path aliases", "write_files: [&file {path: &path /tmp/example}, *file, {path: *path}]", ""},
		{"alias to an invalid value", "package_update: &value true\nruncmd: *value", `cloud-config: key "runcmd" must be a list of commands`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectValidation(t, header+tc.body+"\n", tc.want, SelectableKeys)
		})
	}
}

func TestValidateCloudConfigManyAliases(t *testing.T) {
	const limit = 1048576
	const listSize = 50000
	list := header + "runcmd:\n- &a [" + strings.Repeat("x,", listSize-1) + "x]\n"

	var files strings.Builder
	files.WriteString(header + "write_files:\n- &f\n")
	for i := range 20000 {
		files.WriteString("  key" + strconv.Itoa(i) + ": x\n")
	}
	files.WriteString("  path: /tmp/example\n")

	for _, tc := range []struct {
		name   string
		prefix string
		alias  string
	}{
		{"many aliases to a large list", list, "- *a\n"},
		{"many aliases to a large mapping", files.String(), "- *f\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := (limit - 1 - len(tc.prefix)) / len(tc.alias)
			data := tc.prefix + strings.Repeat(tc.alias, count)
			expectValidation(t, data, "", SelectableKeys)
		})
	}
}

// TestValidateCloudConfigAliasScansOnce counts the shape scans a file's
// ordinary aliases cause, through the real validation path: one scan for each
// resolved node and check kind within a validation call, however often an
// alias repeats it.
//
// The count measures the work one call does, not the caches' lifetime or
// allocation scope. Every call decodes the file again, so each round resolves
// new node pointers, and a cache that outlived the call but was keyed by node
// pointer would still scan each of them once. The two rounds below therefore
// repeat the same deterministic assertion; a second call passing it does not
// show that the caches are per-call.
//
// Focused run (no VM needed):
//
//	go test ./internal/provisioning -run '^TestValidateCloudConfigAliasScansOnce$' -count=1
func TestValidateCloudConfigAliasScansOnce(t *testing.T) {
	// The anchored sequence is an item of packages and the value runcmd's 2
	// aliases resolve to; the anchored mapping is a write_files item and what
	// its 2 aliases resolve to.
	data := `#cloud-config
packages: [&names [git, make]]
runcmd: [*names, *names]
write_files: [&file {path: /tmp/example}, *file, *file]
`

	scansOf := func(t *testing.T) map[string]int {
		t.Helper()
		scans := make(map[string]int)
		err := validateCloudConfig([]byte(data), SelectableKeys, func(check string, node *yaml.Node) {
			switch check {
			case "string list":
				if node.Kind != yaml.SequenceNode {
					t.Errorf("the %s check scanned a %v node, want a sequence", check, node.Kind)
				}
			case "absolute path":
				if node.Kind != yaml.MappingNode {
					t.Errorf("the %s check scanned a %v node, want a mapping", check, node.Kind)
				}
			default:
				t.Errorf("unexpected shape check %q", check)
			}
			scans[check]++
		})
		if err != nil {
			t.Fatalf("validateCloudConfig: %v", err)
		}
		return scans
	}

	for _, round := range []string{"first call", "second call"} {
		t.Run(round, func(t *testing.T) {
			scans := scansOf(t)
			// One scan for the one sequence, which packages checks as its
			// item and runcmd's 2 aliases resolve to, and one for the one
			// mapping, likewise. Each round decodes the file again, so this
			// counts the same work on new nodes, not a reused cache.
			if scans["string list"] != 1 {
				t.Errorf("string-list scans = %d, want 1 for the one sequence", scans["string list"])
			}
			if scans["absolute path"] != 1 {
				t.Errorf("absolute-path scans = %d, want 1 for the one mapping", scans["absolute path"])
			}
			if len(scans) != 2 {
				t.Errorf("checks scanned = %v, want the 2 kinds", scans)
			}
		})
	}
}

func TestValidateCloudConfigAllSelectableKeys(t *testing.T) {
	expectValidation(t, `#cloud-config
package_update: true
package_upgrade: false
packages:
  - git
  - [make, '4.4']
write_files:
  - path: /etc/example
    content: hello
runcmd:
  - echo hello
  - [echo, hello]
ca_certs:
  trusted: [example]
apt:
  sources: {}
yum_repos:
  example: {}
`, "", SelectableKeys)
}
