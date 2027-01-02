package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nogo/herald/internal/config"
	"go.yaml.in/yaml/v3"
)

// stack is one directory below stacks/. Its stack.yml fills the exported fields,
// the commit the others.
type stack struct {
	Runtime string // empty for a stack that is only a route
	Repo    string
	Branch  string
	Release string
	Routes  map[string]string // domain to a target, see site
	Secrets config.Secrets

	tree  string          // Git's name for the content of the whole directory
	files map[string]file // by path inside the directory
}

type file struct {
	object     string
	executable bool
}

var (
	namePattern   = regexp.MustCompile("^[a-z][a-z0-9-]{0,47}$")
	sourcePattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$")
	branchPattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$")
	domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
)

func nameOK(name string) bool { return namePattern.MatchString(name) }

// verify reads every stack of a commit and checks what stack.yml says. A push
// goes through checkFiles as well, which looks into the other files.
func (s server) verify(ctx context.Context, rev string) (map[string]stack, error) {
	if !objectPattern.MatchString(rev) {
		return nil, errors.New("invalid commit")
	}
	stacks, err := s.listStacks(ctx, rev)
	if err != nil {
		return nil, err
	}
	domains := map[string]string{strings.TrimPrefix(s.origin, "https://"): "the approval page"}
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		spec, err := s.define(ctx, stacks[name])
		if err != nil {
			return nil, fmt.Errorf("stacks/%s: %w", name, err)
		}
		if s.local() && len(spec.Routes) > 0 {
			return nil, fmt.Errorf("stacks/%s: a server with local approval has no Caddy routes", name)
		}
		for _, domain := range slices.Sorted(maps.Keys(spec.Routes)) {
			if err := claim(domains, domain, name); err != nil {
				return nil, err
			}
		}
		stacks[name] = spec
	}
	return stacks, nil
}

// claim gives a domain or a port to one stack.
func claim(owners map[string]string, what, name string) error {
	if owner, taken := owners[what]; taken && owner != name {
		return fmt.Errorf("stacks/%s: %s already belongs to %s", name, what, owner)
	}
	owners[what] = name
	return nil
}

// listStacks finds the files of each stack. Compose gets all of them, so a path
// must stay in its directory. Git itself does not check that on a push.
func (s server) listStacks(ctx context.Context, rev string) (map[string]stack, error) {
	list, err := read(s.git(ctx, "ls-tree", "-r", "-t", "-z", rev, "--", "server.json", "stacks"), 4<<20)
	if err != nil {
		return nil, fmt.Errorf("listing the stacks: %w", err)
	}
	stacks := map[string]stack{}
	for entry := range strings.SplitSeq(list, "\x00") {
		meta, full, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || full == "stacks" && fields[1] == "tree" {
			continue
		}
		if full == "server.json" {
			return nil, errors.New("server.json is no longer used, move each stack into its own stacks/NAME/stack.yml and delete the file")
		}
		mode, kind, object := fields[0], fields[1], fields[2]
		name, path, inside := strings.Cut(strings.TrimPrefix(full, "stacks/"), "/")
		if kind != "tree" && !inside {
			return nil, fmt.Errorf("%s: each stack is a directory, stacks/NAME", visible(full))
		}
		if !nameOK(name) || !config.ValidStackName(name) || len(name) > 25 {
			return nil, fmt.Errorf("invalid stack name %q", name)
		}
		spec := stacks[name]
		if spec.files == nil {
			spec.files = map[string]file{}
		}
		switch {
		case !inside:
			spec.tree = object
		case kind == "tree":
		case mode != "100644" && mode != "100755":
			return nil, fmt.Errorf("%s: a stack holds regular files only, no symbolic links and no submodules", visible(full))
		case !fs.ValidPath(path):
			return nil, fmt.Errorf("%q leaves the directory of its stack", full)
		default:
			spec.files[path] = file{object, mode == "100755"}
		}
		stacks[name] = spec
	}
	if len(stacks) > 256 {
		return nil, errors.New("a server has at most 256 stacks")
	}
	return stacks, nil
}

// define reads stack.yml or stack.json into spec.
func (s server) define(ctx context.Context, spec stack) (stack, error) {
	_, yml := spec.files["stack.yml"]
	_, json := spec.files["stack.json"]
	name := "stack.yml"
	switch {
	case yml && json:
		return spec, errors.New("keep stack.yml or stack.json, not both")
	case json:
		name = "stack.json"
	case !yml:
		return spec, errors.New("add stack.yml, every directory below stacks/ is a stack")
	}
	text, err := s.text(ctx, spec, name)
	if err != nil {
		return spec, err
	}
	parsed, err := parseStack(text)
	if err != nil {
		return spec, fmt.Errorf("%s: %w", name, err)
	}
	parsed.tree, parsed.files = spec.tree, spec.files
	if err := parsed.validate(); err != nil {
		return spec, fmt.Errorf("%s: %w", name, err)
	}
	return parsed, nil
}

// text reads a file that Herald interprets itself.
func (s server) text(ctx context.Context, spec stack, name string) (string, error) {
	f, ok := spec.files[name]
	if !ok {
		return "", fmt.Errorf("add %s", name)
	}
	text, err := read(s.git(ctx, "cat-file", "blob", f.object), 1<<20)
	if err != nil || strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("supply %s as text up to 1 MiB", name)
	}
	if !reviewable(text) {
		// Nobody finds such a character by eye.
		if i := strings.IndexFunc(text, hidden); i >= 0 && utf8.ValidString(text) {
			r, _ := utf8.DecodeRuneInString(text[i:])
			return "", fmt.Errorf("%s: line %d has %U: %w", name, strings.Count(text[:i], "\n")+1, r, errHidden)
		}
		return "", fmt.Errorf("%s: %w", name, errHidden)
	}
	return text, nil
}

// parseStack accepts the part of YAML that says what it seems to say. JSON is
// YAML too, so this is the only parser.
func parseStack(text string) (stack, error) {
	var spec stack
	var doc yaml.Node
	dec := yaml.NewDecoder(strings.NewReader(text))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return spec, errors.New("the file is empty")
		}
		return spec, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return spec, errors.New("write one YAML document")
	}
	if err := plain(&doc); err != nil {
		return spec, err
	}
	// This also refuses a key that comes twice.
	dec = yaml.NewDecoder(strings.NewReader(text))
	dec.KnownFields(true)
	if err := dec.Decode(&spec); err != nil {
		reason := strings.TrimPrefix(err.Error(), "yaml: unmarshal errors:\n  ")
		return spec, errors.New(strings.ReplaceAll(reason, "not found in type server.stack", "is not a key of a stack"))
	}
	return spec, nil
}

// plain refuses YAML whose meaning is not in the line that a reviewer reads.
func plain(n *yaml.Node) error {
	switch {
	case n.Kind == yaml.AliasNode || n.Anchor != "":
		return fmt.Errorf("line %d: write the value out, anchors and aliases are not allowed", n.Line)
	case n.ShortTag() == "!!merge":
		return fmt.Errorf("line %d: write the keys out, merges are not allowed", n.Line)
	case n.Style&yaml.TaggedStyle != 0:
		return fmt.Errorf("line %d: tags are not allowed", n.Line)
	case n.ShortTag() == "!!null":
		return fmt.Errorf("line %d: a key has no value", n.Line)
	}
	for _, child := range n.Content {
		if err := plain(child); err != nil {
			return err
		}
	}
	return nil
}

var composeVariable = regexp.MustCompile(`^APP_[A-Z0-9_]+$`)

func (spec stack) validate() error {
	switch spec.Release {
	case "", "continuous", "approval", "manual", "tagged":
	default:
		return errors.New("release must be continuous, tagged, approval or manual")
	}
	switch spec.Runtime {
	case "":
		if len(spec.Routes) == 0 || spec.Repo+spec.Branch+spec.Release != "" || len(spec.Secrets) > 0 {
			return errors.New("add a runtime. A stack without one has routes and nothing else")
		}
	case "podman":
		if spec.Repo+spec.Branch != "" || len(spec.Secrets) > 0 || len(spec.Routes) > 0 {
			return errors.New("podman uses an infrastructure-owned service and a pinned image only")
		}
	case "compose", "quadlet", "native":
	default:
		return errors.New("runtime must be compose, quadlet, native or podman")
	}
	if err := spec.Secrets.Validate(); err != nil {
		return err
	}
	for name := range spec.Secrets {
		if spec.Runtime == "compose" && !composeVariable.MatchString(name) {
			return fmt.Errorf("secret %s: with compose, use capital letters and start with APP_", name)
		}
	}
	for domain, target := range spec.Routes {
		if !domainPattern.MatchString(domain) {
			return fmt.Errorf("route %q is not a domain", domain)
		}
		if _, ok := spec.files[target]; ok && isCaddyFile(target) {
			continue
		}
		if _, err := address(target); err != nil {
			return fmt.Errorf("route %s: %w", domain, err)
		}
	}
	return spec.validateSource()
}

func (spec stack) validateSource() error {
	if spec.Repo == "" && spec.Branch == "" {
		if spec.Release != "" && spec.Release != "manual" {
			return errors.New("only repo stacks have an independent release policy")
		}
		return nil
	}
	if spec.Runtime == "native" {
		return errors.New("native requires an approved binary in the server repo")
	}
	if spec.Release == "tagged" {
		if spec.Branch != "" {
			return errors.New("tagged follows version tags, omit branch")
		}
		spec.Branch = "tagged"
	}
	if !sourcePattern.MatchString(spec.Repo) || !branchPattern.MatchString(spec.Branch) || strings.Contains(spec.Branch, "..") || strings.Contains(spec.Branch, "//") {
		return errors.New("supply a GitHub owner/repo and branch")
	}
	return nil
}
