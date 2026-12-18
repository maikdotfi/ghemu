package ghemu

import (
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// What ghemu reads of a workflow file: the triggers in on: (with types,
// branches and workflows filters, workflow_dispatch inputs and schedule
// crons), run-name, concurrency, permissions, env, and each job's if:,
// timeout-minutes, env and steps. runs-on, needs and matrices are ignored.

type workflowInput struct {
	required bool
	def      any
	hasDef   bool
}

type trigger struct {
	types, branches, branchesIgnore, workflows []string
}

type workflowDef struct {
	path, name, runName string
	events              map[string]bool
	triggers            map[string]*trigger
	dispatch            map[string]workflowInput // workflow_dispatch inputs; nil when it takes none
	crons               []string
	group, cancel       string      // concurrency group and cancel-in-progress, unevaluated
	perms               Permissions // GITHUB_TOKEN's; nil means DefaultWorkflowPermissions
	env                 map[string]string
	jobs                []*jobDef
}

type jobDef struct {
	id, name, ifExpr, timeout string
	env                       map[string]string
	steps                     []*stepDef
}

type stepDef struct {
	name, run, uses, ifExpr string
	env                     map[string]string
}

func strList(n *yaml.Node) []string {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value != "" {
			return []string{n.Value}
		}
	case yaml.SequenceNode:
		var out []string
		for _, c := range n.Content {
			out = append(out, c.Value)
		}
		return out
	}
	return nil
}

func parseWorkflow(b []byte) (*workflowDef, error) {
	var doc struct {
		Name        string            `yaml:"name"`
		RunName     string            `yaml:"run-name"`
		On          yaml.Node         `yaml:"on"`
		Concurrency yaml.Node         `yaml:"concurrency"`
		Permissions yaml.Node         `yaml:"permissions"`
		Env         map[string]string `yaml:"env"`
		Jobs        yaml.Node         `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	w := &workflowDef{name: doc.Name, runName: doc.RunName, events: map[string]bool{}, triggers: map[string]*trigger{}, env: doc.Env}
	switch on := doc.On; on.Kind {
	case yaml.ScalarNode:
		w.addTrigger(on.Value)
	case yaml.SequenceNode:
		for _, n := range on.Content {
			w.addTrigger(n.Value)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(on.Content); i += 2 {
			if err := w.parseTrigger(on.Content[i].Value, on.Content[i+1]); err != nil {
				return nil, err
			}
		}
	}
	switch c := doc.Concurrency; c.Kind {
	case yaml.ScalarNode:
		w.group = c.Value
	case yaml.MappingNode:
		var cc struct {
			Group  string `yaml:"group"`
			Cancel string `yaml:"cancel-in-progress"`
		}
		if err := c.Decode(&cc); err != nil {
			return nil, err
		}
		w.group, w.cancel = cc.Group, cc.Cancel
	}
	switch p := doc.Permissions; p.Kind {
	case yaml.ScalarNode:
		switch p.Value {
		case "write-all":
			w.perms = allPermissions()
		case "read-all":
			w.perms = Permissions{}
			for k := range allPermissions() {
				w.perms[k] = "read"
			}
		}
	case yaml.MappingNode:
		w.perms = Permissions{}
		for i := 0; i+1 < len(p.Content); i += 2 {
			w.perms[strings.ReplaceAll(p.Content[i].Value, "-", "_")] = p.Content[i+1].Value
		}
	}
	if doc.Jobs.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(doc.Jobs.Content); i += 2 {
			id := doc.Jobs.Content[i].Value
			var j struct {
				Name    string            `yaml:"name"`
				If      string            `yaml:"if"`
				Timeout string            `yaml:"timeout-minutes"`
				Env     map[string]string `yaml:"env"`
				Steps   []struct {
					Name string            `yaml:"name"`
					Run  string            `yaml:"run"`
					Uses string            `yaml:"uses"`
					If   string            `yaml:"if"`
					Env  map[string]string `yaml:"env"`
				} `yaml:"steps"`
			}
			if err := doc.Jobs.Content[i+1].Decode(&j); err != nil {
				return nil, err
			}
			jd := &jobDef{id: id, name: j.Name, ifExpr: j.If, timeout: j.Timeout, env: j.Env}
			if jd.name == "" {
				jd.name = id
			}
			for _, s := range j.Steps {
				jd.steps = append(jd.steps, &stepDef{name: s.Name, run: s.Run, uses: s.Uses, ifExpr: s.If, env: s.Env})
			}
			w.jobs = append(w.jobs, jd)
		}
	}
	return w, nil
}

func (w *workflowDef) addTrigger(ev string) *trigger {
	w.events[ev] = true
	t := &trigger{}
	w.triggers[ev] = t
	return t
}

func (w *workflowDef) parseTrigger(ev string, cfg *yaml.Node) error {
	t := w.addTrigger(ev)
	if ev == "schedule" && cfg.Kind == yaml.SequenceNode {
		for _, n := range cfg.Content {
			var s struct {
				Cron string `yaml:"cron"`
			}
			if err := n.Decode(&s); err != nil {
				return err
			}
			if s.Cron != "" {
				w.crons = append(w.crons, s.Cron)
			}
		}
		return nil
	}
	if cfg.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(cfg.Content); i += 2 {
		v := cfg.Content[i+1]
		switch cfg.Content[i].Value {
		case "types":
			t.types = strList(v)
		case "branches":
			t.branches = strList(v)
		case "branches-ignore":
			t.branchesIgnore = strList(v)
		case "workflows":
			t.workflows = strList(v)
		case "inputs":
			if ev != "workflow_dispatch" {
				continue
			}
			var inputs map[string]struct {
				Required bool      `yaml:"required"`
				Default  yaml.Node `yaml:"default"`
			}
			if err := v.Decode(&inputs); err != nil {
				return err
			}
			if len(inputs) > 0 {
				w.dispatch = map[string]workflowInput{}
			}
			for name, in := range inputs {
				wi := workflowInput{required: in.Required}
				if in.Default.Kind != 0 {
					wi.hasDef = true
					var d any
					_ = in.Default.Decode(&d)
					wi.def = d
				}
				w.dispatch[name] = wi
			}
		}
	}
	return nil
}

// GitHub's default activity types, for events whose default is not "all".
var defaultTypes = map[string][]string{"pull_request": {"opened", "synchronize", "reopened"}, "merge_group": {"checks_requested"}}

// matches reports whether the event, with payload p, starts the workflow.
func (w *workflowDef) matches(ev Event, p map[string]any) bool {
	t := w.triggers[ev.Name]
	if t == nil {
		return false
	}
	types := t.types
	if len(types) == 0 {
		types = defaultTypes[ev.Name]
	}
	if len(types) > 0 && !slices.Contains(types, ev.Action) {
		return false
	}
	branch := ""
	switch ev.Name {
	case "workflow_run":
		if len(t.workflows) > 0 && !slices.Contains(t.workflows, exprString(pick(p, "workflow_run", "name"))) {
			return false
		}
		branch = exprString(pick(p, "workflow_run", "head_branch"))
	case "pull_request":
		branch = exprString(pick(p, "pull_request", "base", "ref"))
	case "push":
		branch = strings.TrimPrefix(exprString(p["ref"]), "refs/heads/")
	case "merge_group":
		branch = strings.TrimPrefix(exprString(pick(p, "merge_group", "base_ref")), "refs/heads/")
	}
	if len(t.branches) > 0 && !anyGlob(t.branches, branch) {
		return false
	}
	if len(t.branchesIgnore) > 0 && anyGlob(t.branchesIgnore, branch) {
		return false
	}
	return true
}

func pick(v any, path ...string) any {
	for _, p := range path {
		v = property(v, p)
	}
	return v
}

// anyGlob matches s against GitHub filter patterns: * matches within a path
// segment, ** across them.
func anyGlob(pats []string, s string) bool {
	for _, pat := range pats {
		var b strings.Builder
		b.WriteString("^")
		for i := 0; i < len(pat); i++ {
			if pat[i] != '*' {
				b.WriteString(regexp.QuoteMeta(pat[i : i+1]))
			} else if i+1 < len(pat) && pat[i+1] == '*' {
				b.WriteString(".*")
				i++
			} else {
				b.WriteString("[^/]*")
			}
		}
		if ok, _ := regexp.MatchString(b.String()+"$", s); ok {
			return true
		}
	}
	return false
}

// workflowsAt returns the workflows in .github/workflows at commit sha,
// sorted by path. Files that don't parse are left out. e.mu must be held.
func (e *Emulator) workflowsAt(r *repo, sha string) []*workflowDef {
	if sha == "" {
		return nil
	}
	if r.wfSHA == sha {
		return r.wfDefs
	}
	out, err := e.runGit(r.gitDir, nil, nil, "ls-tree", "--name-only", sha, ".github/workflows/")
	if err != nil {
		return nil
	}
	var defs []*workflowDef
	for _, p := range strings.Fields(out) {
		if !strings.HasSuffix(p, ".yml") && !strings.HasSuffix(p, ".yaml") {
			continue
		}
		b, ok := e.showFile(r.gitDir, sha, p)
		if !ok {
			continue
		}
		if def, err := parseWorkflow(b); err == nil {
			def.path = p
			if def.name == "" {
				def.name = p
			}
			defs = append(defs, def)
		}
	}
	r.wfSHA, r.wfDefs = sha, defs
	return defs
}
