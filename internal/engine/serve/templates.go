package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"

	"gopkg.in/yaml.v3"

	"hop.top/flo/internal/access/restrict"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/triggers"
	"hop.top/flo/spec"
	"hop.top/flo/spec/cel"
	"hop.top/flo/spec/flowcheck"
	"hop.top/flo/spec/node"
	specrun "hop.top/flo/spec/run"
)

// TemplatesDir is the directory of a platform pack holding its templates, the
// flows a service tenant may have: <packs>/<pack>/templates/*.yaml.
const TemplatesDir = "templates"

const maxTemplateName = 128

var templateNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Template is a flow installed with a platform pack, read and checked once.
type Template struct {
	File, Name, Version, Hash string
	Source                    []byte
	Flow                      *spec.Flow
	Values                    restrict.Values
	// Triggers are the trigger kinds, Actions the action types.
	Triggers, Actions []string
	checked           Checked
}

// Templates are the templates of one pack.
type Templates struct {
	mu     sync.RWMutex
	byHash map[string]*Template
	byRef  map[string]*Template // name@version
}

func (c *Templates) hash(h string) *Template {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.byHash[h]
}

func (c *Templates) ref(name, version string) *Template {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.byRef[name+"@"+version]
}

func (c *Templates) add(t *Template) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	ref := t.Name + "@" + t.Version
	if other := c.byRef[ref]; other != nil {
		return fmt.Errorf("%s is installed twice, here and in %s", ref, filepath.Base(other.File))
	}
	c.byRef[ref], c.byHash[t.Hash] = t, t
	return nil
}

// catalog is what was read for one pack.
type catalog struct {
	templates *Templates
	err       error
}

// Templates returns the templates of the installed pack, reading them the
// first time. A template that cannot be read or is unreasonable is an error
// naming its file, and then the pack has none.
func (e *Engine) Templates(pack string) (*Templates, error) {
	e.catalogMu.Lock()
	defer e.catalogMu.Unlock()
	if c, ok := e.catalogs[pack]; ok {
		return c.templates, c.err
	}
	t, err := e.readTemplates(pack)
	if e.catalogs == nil {
		e.catalogs = map[string]catalog{}
	}
	e.catalogs[pack] = catalog{templates: t, err: err}
	return t, err
}

// packDir is the directory of an installed pack, "" for one not installed.
func (e *Engine) packDir(pack string) string {
	for _, lp := range e.Nodes.Packs.Loaded {
		if lp.Pack.Pack == pack {
			return filepath.Join(e.Nodes.Packs.Dir, filepath.FromSlash(lp.Dir))
		}
	}
	return ""
}

func (e *Engine) readTemplates(pack string) (*Templates, error) {
	out := &Templates{byHash: map[string]*Template{}, byRef: map[string]*Template{}}
	root := e.packDir(pack)
	if root == "" {
		return out, nil
	}
	// Whatever a template says, the nodes it reaches read outside data too.
	if err := e.checkNodes(pack); err != nil {
		return nil, err
	}
	dir := filepath.Join(root, TemplatesDir)
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, core.Errorf(core.CodeUsage, "pack %s: templates: %w", pack, err)
	}
	var errs []error
	for _, ent := range ents { // ReadDir sorts by name
		if x := filepath.Ext(ent.Name()); ent.IsDir() || (x != ".yaml" && x != ".yml") {
			continue
		}
		if err := e.readTemplate(pack, filepath.Join(dir, ent.Name()), out); err != nil {
			errs = append(errs, core.Errorf(core.CodeUsage, "pack %s: template %s: %w", pack, ent.Name(), err))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// checkNodes holds the nodes of the platform pack that a service tenant's
// flow can reach to the forms of its templates. Nodes no such flow can use,
// and other packs', keep the whole language.
func (e *Engine) checkNodes(pack string) error {
	policy := restrict.Policy{Pack: pack, Profile: e.Config.Engine}
	var errs []error
	for _, lp := range e.Nodes.Packs.Loaded {
		if lp.Pack.Pack != pack {
			continue
		}
		for _, n := range lp.Entries() {
			if policy.Node(n.Spec, string(node.LayerPack), pack) != nil {
				continue
			}
			for _, x := range n.Spec.Expressions() {
				if err := cel.CheckExpressionForms(x.Field, x.Text, x.Bare); err != nil {
					errs = append(errs, core.Errorf(core.CodeUsage, "pack %s: node file %s: %w", pack, n.Source.Path, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) readTemplate(pack, path string, into *Templates) error {
	f, err := os.Open(path) //nolint:gosec // a file of an installed pack
	if err != nil {
		return err //nolint:wrapcheck // the caller names the file
	}
	defer f.Close() //nolint:errcheck // read only
	data, err := io.ReadAll(io.LimitReader(f, restrict.MaxDocumentBytes+1))
	if err != nil {
		return err //nolint:wrapcheck // the caller names the file
	}
	t, err := e.checkTemplate(pack, data)
	if err != nil {
		return err
	}
	t.File = path
	return into.add(t)
}

// checkTemplate reads a template and refuses one that is unreasonable for a
// process that serves every tenant.
func (e *Engine) checkTemplate(pack string, data []byte) (*Template, error) {
	if len(data) > restrict.MaxDocumentBytes {
		return nil, fmt.Errorf("larger than %d bytes", restrict.MaxDocumentBytes)
	}
	if err := noAliases(data); err != nil {
		return nil, err
	}
	fl, err := spec.ParseFlow(bytes.NewReader(data), "flow.yaml")
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller names the file
	}
	if !templateNameRe.MatchString(fl.Name) || len(fl.Name) > maxTemplateName || fl.Version == "" {
		return nil, fmt.Errorf("want a flow name of lower case letters, digits and - (at most %d), and a version", maxTemplateName)
	}
	policy := restrict.Policy{Pack: pack, Profile: e.Config.Engine}
	if err := violation(policy.Document(fl)); err != nil {
		return nil, err
	}
	none := &spec.DirLocator{} // nothing to include
	steps, err := spec.Expand(fl, none)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller names the file
	}
	// Before the type check: a form that is not listed is named as such.
	if err := cel.CheckForms(fl, steps); err != nil {
		return nil, err //nolint:wrapcheck // the caller names the file
	}
	if err := cel.Validate(fl); err != nil {
		return nil, err //nolint:wrapcheck // the caller names the file
	}
	values, err := restrict.ParseValues(fl)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller names the file
	}
	loc, err := e.Nodes.Locator("")
	if err != nil {
		return nil, err
	}
	caps := capabilitiesOf(fl, loc, none)
	view := grantView{e.Config.Engine: caps}
	rep := reportOf(fl, flowcheck.Check(fl, flowcheck.Options{Nodes: loc, Flows: none, Grants: view, LocalHosts: e.localHosts}))
	if err := rep.Err(); err != nil {
		return nil, err
	}
	if err := violation(policy.Flow(fl, steps, func(ref string) (*node.Spec, string, string, error) {
		n, err := loc.Locate(ref)
		if err != nil {
			return nil, "", "", err //nolint:wrapcheck // the resolver's own error
		}
		return n.Spec, string(n.Source.Layer), n.Source.Pack, nil
	})); err != nil {
		return nil, err
	}
	set, err := specrun.Decode(fl)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller names the file
	}
	if len(set.Triggers) > restrict.MaxTriggers {
		return nil, fmt.Errorf("on: at most %d triggers", restrict.MaxTriggers)
	}
	out := &Template{
		Name: fl.Name, Version: fl.Version, Hash: fl.Hash, Source: data, Flow: fl, Values: values,
		Triggers: []string{}, Actions: []string{},
		checked: Checked{Flow: fl, Report: rep, Capabilities: caps},
	}
	for _, tr := range set.Triggers {
		if tr.Kind == specrun.TriggerSchedule {
			if err := triggers.CheckBounded(tr, restrict.MinScheduleInterval); err != nil {
				return nil, err //nolint:wrapcheck // the caller names the file
			}
		}
		if k := string(tr.Kind); !slices.Contains(out.Triggers, k) {
			out.Triggers = append(out.Triggers, k)
		}
	}
	var walk func([]spec.Step)
	walk = func(ss []spec.Step) {
		for i := range ss {
			if u := ss[i].Uses; u != "" && !slices.Contains(out.Actions, u) {
				out.Actions = append(out.Actions, u)
			}
			walk(ss[i].Steps)
		}
	}
	walk(fl.Steps)
	limits := policy.Limits().Expr
	limits.Cost = restrict.MaxDryCost
	group, _ := fl.Concurrency["group"].(string)
	err = cel.CheckDry(context.Background(), fl, group, values.Widest(), cel.WithLimits(limits))
	if err != nil {
		return nil, fmt.Errorf("dry evaluation, at most %d cost units: %w", restrict.MaxDryCost, err)
	}
	return out, nil
}

// noAliases refuses YAML anchors and aliases, before anything expands them:
// one value written once would count as many.
func noAliases(data []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("invalid yaml: %w", err)
	}
	var walk func(*yaml.Node) error
	walk = func(n *yaml.Node) error {
		if n.Kind == yaml.AliasNode || n.Anchor != "" {
			return fmt.Errorf("line %d: anchors and aliases are not offered", n.Line)
		}
		for _, c := range n.Content {
			if err := walk(c); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(&doc)
}

func notInstalled(flow, version, hash string) error {
	return core.Errorf(core.CodeFlowRestricted, "flow %s: version %.32s (%.12s) is not an installed template; apply an installed one", flow, version, hash)
}

// catalogOf is the templates a tenant's flows are of; nil for a tenant that
// is not a service tenant.
func (e *Engine) catalogOf(tenant core.TenantID) (*Templates, error) {
	p, ok, err := e.Policy(tenant)
	if err != nil || !ok {
		return nil, err
	}
	return e.Templates(p.Pack)
}

// installed is the template a stored version of a service tenant is, checked
// on the bytes stored; nil for another tenant. It is asked before those bytes
// are read as a flow.
func (e *Engine) installed(tenant core.TenantID, v core.FlowVersion) (*Template, error) {
	c, err := e.catalogOf(tenant)
	if err != nil || c == nil {
		return nil, err
	}
	sum := hashOf(v.Source)
	t := c.hash(sum)
	if t == nil || v.Hash != sum || v.Name != t.Name || v.Bundle != "" {
		return nil, notInstalled(v.Name, v.Version, v.Hash)
	}
	return t, nil
}

// admit is core.StarterDeps.Admit.
func (e *Engine) admit(tenant core.TenantID, v core.FlowVersion) (map[string]any, error) {
	t, err := e.installed(tenant, v)
	if err != nil || t == nil {
		return nil, err
	}
	return t.Values.Bind(v.Values)
}

// checkedTemplate answers Flows.Check for a service tenant: its document is
// an installed template, or refused. ok is false for another tenant.
func (e *Engine) checkedTemplate(tenant core.TenantID, src Source) (Checked, bool, error) {
	c, err := e.catalogOf(tenant)
	if err != nil || c == nil {
		return Checked{}, false, err
	}
	t := c.hash(hashOf(src.Data))
	if t == nil || src.Bundle != "" {
		return Checked{}, true, core.New(core.CodeFlowRestricted, "a service tenant takes installed templates only: this document is not one")
	}
	return t.checked, true, nil
}

// Described is what a list of flows says of one version, from its template
// and never from the document stored.
type Described struct {
	Installed         bool
	Triggers, Actions []string
}

// Describe returns what is known of a service tenant's version. It reads the
// bytes stored to tell whether they are the template's, never as a flow.
func (e *Engine) Describe(tenant core.TenantID, v core.FlowVersion) (Described, error) {
	out := Described{Triggers: []string{}, Actions: []string{}}
	c, err := e.catalogOf(tenant)
	if err != nil || c == nil {
		return out, err
	}
	source, err := e.Store.Source(context.Background(), tenant, v.Name, v.Hash)
	if err != nil {
		return out, err //nolint:wrapcheck // *core.Error
	}
	v.Source = source
	if t, err := e.installed(tenant, v); err == nil {
		out = Described{Installed: true, Triggers: t.Triggers, Actions: t.Actions}
	}
	return out, nil
}

// ApplyTemplate gives a service tenant the template of that name and version
// with its values. A version it already holds takes the new values; runs
// under way keep theirs. Applying does not activate.
func (e *Engine) ApplyTemplate(ctx context.Context, tenant core.TenantID, name, version string, values map[string]any) (ApplyResult, error) {
	if err := e.ServiceTenant(tenant); err != nil {
		return ApplyResult{}, err
	}
	c, err := e.catalogOf(tenant)
	if err != nil {
		return ApplyResult{}, err
	}
	t := c.ref(name, version)
	if t == nil {
		return ApplyResult{}, core.Errorf(core.CodeTemplateNotFound, "no template %.128s of version %.64s is installed", name, version)
	}
	bound, err := t.Values.Bind(values)
	if err != nil {
		return ApplyResult{}, err
	}
	// Only what was given is kept, typed; defaults are the template's.
	given := map[string]any{}
	for k := range values {
		given[k] = bound[k]
	}
	if err := e.checkQuota(ctx, tenant); err != nil {
		return ApplyResult{}, err
	}
	defer e.Flows.lock(tenant)()
	v, created, err := e.Services.Flows.PutVersion(ctx, core.NewFlowVersion{
		Tenant: tenant, Name: t.Name, Version: t.Version, Hash: t.Hash, Source: t.Source, Values: given, At: e.Config.Clock.Now(),
	})
	if err != nil {
		return ApplyResult{}, err //nolint:wrapcheck // port error passes through
	}
	if !created {
		if err := e.Store.SetTemplate(ctx, tenant, t.Name, t.Hash, t.Source, given); err != nil {
			return ApplyResult{}, err //nolint:wrapcheck // *core.Error
		}
		v.Values = given
	}
	if err := e.Store.MarkApplied(ctx, tenant, t.Name, t.Hash); err != nil {
		return ApplyResult{}, err //nolint:wrapcheck // *core.Error
	}
	return ApplyResult{Version: v, Created: created, Report: t.checked.Report}, nil
}
