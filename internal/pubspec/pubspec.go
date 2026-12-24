// Package pubspec parses and validates the pubspec.yaml of an uploaded
// package.
//
// The YAML is read the way Dart's yaml package reads it, because the JSON
// form produced here is what clients receive and resolve against: only null,
// booleans, numbers and strings exist as scalar types (a bare date stays a
// string), duplicate keys are an error, and "<<" is an ordinary key.
package pubspec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/kem-labs/pubpkg/internal/pubsemver"
)

// Pubspec is a validated pubspec.
type Pubspec struct {
	Name    string
	Version pubsemver.Version
	// JSON is the whole pubspec as a JSON object.
	JSON json.RawMessage
}

// MaxNameLength is the longest package name accepted, as on pub.dev.
const MaxNameLength = 64

// Limits on the document's shape. They bound the work done on hostile input,
// notably YAML aliases that expand exponentially.
const (
	maxNodes = 100_000
	maxDepth = 64
)

var nameRE = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// reservedWords cannot be package names because a package name must be a
// valid Dart identifier.
var reservedWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`assert break case catch class const continue default do else enum
		extends false final finally for if in is new null rethrow return super switch this throw true
		try var void while with`) {
		reservedWords[w] = true
	}
}

// Parse reads and validates a pubspec. Every error it returns is a problem
// with the input and is worded for the person publishing the package.
func Parse(data []byte) (*Pubspec, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("pubspec.yaml is not valid UTF-8")
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("pubspec.yaml is not valid YAML: %s", strings.TrimPrefix(err.Error(), "yaml: "))
	}
	if doc.Kind == 0 {
		return nil, errors.New("pubspec.yaml is empty")
	}

	c := converter{}
	value, err := c.convert(&doc, 0)
	if err != nil {
		return nil, fmt.Errorf("pubspec.yaml: %w", err)
	}
	root, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("pubspec.yaml must be a mapping of keys to values")
	}

	p := &Pubspec{}
	if p.Name, err = validateName(root["name"]); err != nil {
		return nil, err
	}
	if p.Version, err = validateVersion(root["version"]); err != nil {
		return nil, err
	}
	for _, key := range []string{"description", "homepage", "repository", "issue_tracker", "documentation", "publish_to"} {
		if v, present := root[key]; present && v != nil {
			if _, ok := v.(string); !ok {
				return nil, fmt.Errorf("pubspec.yaml: %q must be a string", key)
			}
		}
	}
	for _, key := range []string{"environment", "dependencies", "dev_dependencies", "dependency_overrides"} {
		if err := validateDependencyMap(key, root[key]); err != nil {
			return nil, err
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(root); err != nil {
		return nil, fmt.Errorf("pubspec.yaml cannot be represented as JSON: %w", err)
	}
	p.JSON = bytes.TrimRight(buf.Bytes(), "\n")
	return p, nil
}

func validateName(v any) (string, error) {
	name, ok := v.(string)
	switch {
	case v == nil:
		return "", errors.New(`pubspec.yaml is missing the "name" field`)
	case !ok:
		return "", errors.New(`pubspec.yaml: "name" must be a string`)
	case len(name) > MaxNameLength:
		return "", fmt.Errorf("package name %q is longer than %d characters", name, MaxNameLength)
	case !nameRE.MatchString(name):
		return "", fmt.Errorf("package name %q is not valid: use lowercase letters, digits and underscores, and do not start with a digit", name)
	case reservedWords[name]:
		return "", fmt.Errorf("package name %q is a reserved word in Dart", name)
	}
	return name, nil
}

func validateVersion(v any) (pubsemver.Version, error) {
	text, ok := v.(string)
	switch {
	case v == nil:
		return pubsemver.Version{}, errors.New(`pubspec.yaml is missing the "version" field`)
	case !ok:
		// "version: 1.0" is a number in YAML.
		return pubsemver.Version{}, errors.New(`pubspec.yaml: "version" must be a string of the form 1.2.3`)
	}
	version, err := pubsemver.Parse(text)
	if err != nil {
		return pubsemver.Version{}, fmt.Errorf("version %q is not valid: it must have the form 1.2.3, optionally followed by a pre-release (-beta.1) or a build (+4)", text)
	}
	return version, nil
}

func validateDependencyMap(key string, v any) error {
	if v == nil {
		return nil
	}
	deps, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("pubspec.yaml: %q must be a mapping", key)
	}
	for name, spec := range deps {
		switch spec.(type) {
		case nil, string, map[string]any:
		default:
			return fmt.Errorf("pubspec.yaml: %s.%s must be a version constraint or a mapping", key, name)
		}
	}
	return nil
}

type converter struct {
	nodes int
}

func (c *converter) convert(n *yaml.Node, depth int) (any, error) {
	c.nodes++
	if c.nodes > maxNodes {
		return nil, errors.New("document is too large")
	}
	if depth > maxDepth {
		return nil, errors.New("document is nested too deeply")
	}

	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) != 1 {
			return nil, errors.New("unexpected document structure")
		}
		return c.convert(n.Content[0], depth)

	case yaml.AliasNode:
		if n.Alias == nil {
			return nil, errors.New("unresolved alias")
		}
		return c.convert(n.Alias, depth+1)

	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, item := range n.Content {
			v, err := c.convert(item, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil

	case yaml.MappingNode:
		out := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			for k.Kind == yaml.AliasNode && k.Alias != nil {
				k = k.Alias
			}
			if k.Kind != yaml.ScalarNode {
				return nil, fmt.Errorf("line %d: a key must be a plain value, not a list or mapping", k.Line)
			}
			if _, dup := out[k.Value]; dup {
				return nil, fmt.Errorf("line %d: duplicate key %q", k.Line, k.Value)
			}
			v, err := c.convert(n.Content[i+1], depth+1)
			if err != nil {
				return nil, err
			}
			out[k.Value] = v
		}
		return out, nil

	case yaml.ScalarNode:
		return scalar(n), nil
	}
	return nil, errors.New("unsupported YAML construct")
}

// scalar resolves a scalar to null, a bool, a number or a string.
func scalar(n *yaml.Node) any {
	switch n.ShortTag() {
	case "!!null":
		return nil
	case "!!bool":
		switch n.Value {
		case "true", "True", "TRUE":
			return true
		case "false", "False", "FALSE":
			return false
		}
	case "!!int":
		if v, ok := parseInt(n.Value); ok {
			return v
		}
	case "!!float":
		if v, ok := parseFloat(n.Value); ok {
			return v
		}
	}
	return n.Value
}

var (
	decimalRE = regexp.MustCompile(`^[-+]?[0-9]+$`)
	hexRE     = regexp.MustCompile(`^0x[0-9a-fA-F]+$`)
	octalRE   = regexp.MustCompile(`^0o[0-7]+$`)
	// jsonNumberRE matches text that is already a valid JSON number.
	jsonNumberRE = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][-+]?[0-9]+)?$`)
	floatRE      = regexp.MustCompile(`^[-+]?(\.[0-9]+|[0-9]+(\.[0-9]*)?)([eE][-+]?[0-9]+)?$`)
)

// parseInt accepts the integer forms of the YAML 1.2 core schema. Other forms
// that the YAML library recognises, such as 1_000 or 0b11, are strings in
// Dart and are left as strings here.
func parseInt(s string) (any, bool) {
	var (
		v   int64
		err error
	)
	switch {
	case decimalRE.MatchString(s):
		v, err = strconv.ParseInt(strings.TrimPrefix(s, "+"), 10, 64)
	case hexRE.MatchString(s):
		v, err = strconv.ParseInt(s[2:], 16, 64)
	case octalRE.MatchString(s):
		v, err = strconv.ParseInt(s[2:], 8, 64)
	default:
		return nil, false
	}
	if err != nil {
		return nil, false
	}
	return v, true
}

func parseFloat(s string) (any, bool) {
	if !floatRE.MatchString(s) {
		// Infinity, NaN and anything exotic: JSON has no form for these.
		return nil, false
	}
	if jsonNumberRE.MatchString(s) {
		// Keep the text, so that 1.0 is served as 1.0 and not as 1.
		return json.Number(s), true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, false
	}
	return f, true
}

// ValidateName reports whether name can be the name of a package.
func ValidateName(name string) error {
	_, err := validateName(name)
	return err
}
