package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/scalecraft-dev/darkplum/cli/internal/install"
)

// Running `darkplum init` again is how an install's settings are looked at and
// changed. It shows what the install has now, says what cannot change, and asks
// what to change. Nothing here mentions files: the settings are the install's,
// wherever they are kept.

// pickInstall decides which install an interactive `init` is about. It returns
// the install's name, or "" when init should make a new one. With --install the
// named install must exist; with a cluster name that is already an install, that
// install; with other installs on the machine, the operator chooses (a bare
// `darkplum init` must not quietly make a second install next to the one they
// meant).
func (c *InitCmd) pickInstall(env *initEnv, home install.Home) (string, error) {
	names, err := install.List(home)
	if err != nil {
		return "", err
	}
	has := func(n string) bool {
		for _, x := range names {
			if x == n {
				return true
			}
		}
		return false
	}
	switch {
	case c.installName != "" && has(c.installName):
		return c.installName, nil
	case has(c.ClusterName):
		return c.ClusterName, nil
	case len(names) == 0:
		return "", nil
	}
	opts := make([]Option, 0, len(names)+1)
	for _, n := range names {
		opts = append(opts, Option{"Review and change " + n, "an install on this machine"})
	}
	opts = append(opts, Option{"Create another install", "named " + c.ClusterName})
	i, err := env.prompt.Select("You already have an install. What do you want to do?", opts, 0)
	if err != nil {
		return "", err
	}
	if i == len(names) {
		return "", nil
	}
	return names[i], nil
}

func listOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// existingInstall shows the install at dir and asks what to change. done is true
// when init has nothing more to do (changed, left alone, or failed); false means
// the operator chose to start over and the full interview follows.
func (c *InitCmd) existingInstall(env *initEnv, dir string, raw map[string]string) (done bool, err error) {
	w := env.out
	tf, err := readTFVars(filepath.Join(dir, "terraform.tfvars"))
	if err != nil {
		return true, env.fail("install settings", firstLine(err.Error()), restartHint(env), "cannot read the install's settings")
	}
	var rec install.Record
	if in, oerr := install.OpenDir(dir, c.ClusterName); oerr == nil {
		rec, _ = in.Load()
	}
	describeInstall(w, c.ClusterName, tf, rec)

	web := "Add the private address"
	if raw["web_domain"] != "" {
		web = "Change the private address"
	}
	i, err := env.prompt.Select("What do you want to change?", []Option{
		{web, "the name your team opens, and the networks that may reach it"},
		{"Start over", "asks every question again"},
		{"Change model hosting", "Bedrock only, or add a self-hosted model on a GPU"},
		{"Change the semantic router", "the optional in-cluster classifier for routed aliases: on or off"},
		{"Nothing", "leave the install as it is"},
	}, 4)
	if err != nil {
		return true, err
	}
	switch i {
	case 0:
		return true, c.mergeWeb(env, dir)
	case 1:
		return false, nil
	case 2:
		return true, c.changeHosting(env, dir, tf)
	case 3:
		return true, c.changeRouter(env, dir, rec)
	}
	fmt.Fprintln(w, sDim("nothing changed"))
	return true, nil
}

// describeInstall prints the install's current settings.
func describeInstall(w interface{ Write([]byte) (int, error) }, name string, tf tfvarsInfo, rec install.Record) {
	row := func(k, v string) { fmt.Fprintf(w, "  %s  %s\n", sDim(fmt.Sprintf("%-8s", k)), v) }
	first := func(k string) string {
		if v := tfStrings(tf.Raw[k]); len(v) > 0 {
			return v[0]
		}
		return ""
	}
	fmt.Fprintf(w, "%s\n", sHeader("▸ This install, as it is now"))
	row("install", name)
	cluster := first("cluster_name")
	if cluster == "" {
		cluster = name
	}
	row("cluster", cluster+" "+sDim("(fixed once the install exists)"))
	row("region", tf.Region+" "+sDim("(fixed)"))
	row("account", strings.Join(tf.AccountIDs, ", ")+" "+sDim("(fixed)"))
	if tf.Profile != "" {
		row("profile", tf.Profile)
	} else {
		row("profile", sDim("the default credential chain"))
	}
	if tf.GPUDesired > 0 {
		row("models", fmt.Sprintf("Bedrock + self-hosted: %d × %s, %s", tf.GPUDesired, orDefault(tf.GPUType, defaultGPUInstance), orDefault(first("model_name"), modelCatalog[0].ID)))
		row("context", orDefault(tf.Raw["model_max_len"], strconv.Itoa(defaultMaxModelLen))+" tokens (prompt + output; change with --max-model-len)")
	} else {
		row("models", "Bedrock only")
	}
	if a := webAddressFrom(tf); a.hostname != "" {
		row("address", a.url()+" "+sDim("(from "+strings.Join(a.allowed, ", ")+")"))
	} else {
		row("address", sDim("none yet"))
	}
	if rec.SemanticRouter {
		row("router", "on "+sDim("(the in-cluster intent classifier for routed aliases)"))
	} else {
		row("router", sDim("off"))
	}
	if tf.Raw["db_deletion_protection"] == "false" {
		row("database", sWarn("test install: one-day backups, no deletion protection"))
	}
	if rec.Bundle != "" {
		row("deployed", rec.Bundle)
	} else {
		row("deployed", sDim("not yet"))
	}
	fmt.Fprintln(w)
}

// restartHint says how to answer the questions again: a menu choice at a
// terminal, --force for a script.
func restartHint(env *initEnv) string {
	if env.interactive {
		return "choose Start over to answer the questions again"
	}
	return "run `darkplum init` at a terminal and choose Start over (--force re-asks everything with fresh defaults, a GPU install included: restate every setting, e.g. --mode gpu --model … --gpu-count …)"
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// changeHosting switches an install between Bedrock only and Bedrock plus a
// self-hosted model, or changes the self-hosted model and the number of GPU
// nodes. The cluster's zones are fixed, so a GPU type those zones do not offer is
// refused rather than moved.
func (c *InitCmd) changeHosting(env *initEnv, dir string, tf tfvarsInfo) error {
	w := env.out
	if tf.Region == "" || len(tf.AccountIDs) == 0 {
		return env.fail("install settings", "no region or account", restartHint(env), "the install's settings are incomplete")
	}
	s := &settings{profile: tf.Profile, region: tf.Region, gpuCount: c.GPUCount}
	if !c.gpuCountSet && tf.GPUDesired > 0 && !env.interactive {
		s.gpuCount = tf.GPUDesired // a script that did not name a count keeps the install's
	}
	record := func(r checkResult) {
		printCheckTo(w, r)
		s.checks = append(s.checks, r)
	}
	cloud := env.newCloud(tf.Profile)
	fmt.Fprintf(w, "%s resolving AWS identity…\n", sDim("…"))
	id, err := cloud.Identity()
	if err != nil {
		return env.fail("aws credentials", firstLine(err.Error()), "run `aws sso login` / `aws configure` for the install's profile", "cannot resolve AWS credentials")
	}
	if !contains(tf.AccountIDs, id.Account) {
		return env.fail("aws account", fmt.Sprintf("credentials are for %s, the install is in %s", id.Account, strings.Join(tf.AccountIDs, ",")),
			"use the install's profile", "credentials for another account")
	}
	s.account = id.Account
	record(checkResult{name: "aws account", status: checkPass, detail: id.Account + " (the install's account)"})

	current := 0
	if tf.GPUDesired > 0 {
		current = 1
	}
	mode := c.Mode
	if mode == "" && c.Model != "" {
		mode = "gpu"
	}
	if mode == "" && (c.gpuCountSet || c.GPUInstance != "" || c.ModelRevision != "") {
		mode = []string{"bedrock", "gpu"}[current] // a hosting flag with no mode keeps the current one
	}
	if mode == "" {
		i, err := env.prompt.Select("How should Darkplum run models?", []Option{
			{"Bedrock only", "no GPU"},
			{"Self-hosted GPU", "adds a self-hosted model on a g5 GPU node"},
		}, current)
		if err != nil {
			return err
		}
		mode = []string{"bedrock", "gpu"}[i]
	}
	s.gpu = mode == "gpu"
	s.model = modelCatalog[0]

	var kvs []tfvarsKV
	drop := map[string]bool{"gpu_desired_size": true, "gpu_instance_types": true, "model_name": true, "model_revision": true, "served_model_name": true}
	if s.gpu {
		if c.keepModel {
			// Only the count or the instance changes: the model stays as pinned, with no
			// catalog or Hugging Face lookup (which could refuse a gated or offline one).
			id, rev := firstVal(tf.Raw, "model_name"), firstVal(tf.Raw, "model_revision")
			served := firstVal(tf.Raw, "served_model_name")
			if served == "" {
				served = servedNameFor(id)
			}
			s.model = catalogModel{ID: id, Revision: rev, Served: served}
			s.gpuInstance = orDefault(c.GPUInstance, currentGPUInstance(tf.Raw))
			record(checkResult{name: "model", status: checkPass, detail: fmt.Sprintf("%s @ %s (unchanged)", id, shortSHA(rev))})
			record(checkResult{name: "gpu instance", status: checkPass, detail: s.gpuInstance})
		} else if err := c.chooseModel(env, s, record); err != nil {
			return err
		}
		count := s.gpuCount
		if env.interactive && !c.gpuCountSet {
			def := tf.GPUDesired
			if def < 1 {
				def = 1
			}
			ans, err := env.prompt.Ask("GPU nodes (each self-hosted model takes one)", strconv.Itoa(def), func(v string) error {
				n, e := strconv.Atoi(strings.TrimSpace(v))
				if e != nil || n < 1 || n > 8 {
					return fmt.Errorf("enter a number from 1 to 8")
				}
				return nil
			})
			if err != nil {
				return err
			}
			count, _ = strconv.Atoi(strings.TrimSpace(ans))
		}
		s.gpuCount = count
		// The cluster's zones are fixed: the GPU type has to be offered in every one.
		offered, err := cloud.OfferedZones(tf.Region, defaultCPUInstance, s.gpuInstance)
		if err != nil {
			return env.fail("availability zones", firstLine(err.Error()), "needs ec2:DescribeInstanceTypeOfferings in "+tf.Region, "could not read instance offerings")
		}
		for _, az := range tf.AZs {
			if !contains(offered, az) {
				return env.fail("availability zones", fmt.Sprintf("%s is not offered in %s", s.gpuInstance, az),
					"this install's zones are fixed; choose a model that fits another GPU type, or create a new install", "the GPU type is not offered in the install's zones")
			}
		}
		record(checkResult{name: "availability zones", status: checkPass, detail: s.gpuInstance + " is offered in " + strings.Join(tf.AZs, ", ")})
		q := cloud.GPUQuota(tf.Region, s.gpuInstance)
		record(q)
		if q.status == checkFail {
			if !env.interactive {
				return reportedErr("GPU quota too low for %s in %s", s.gpuInstance, tf.Region)
			}
			ok, err := env.prompt.Confirm("Continue anyway? The GPU node will not schedule until the quota is raised", false)
			if err != nil {
				return err
			}
			if !ok {
				return reportedErr("stopped: raise the GPU quota (or choose Bedrock only) and run init again")
			}
		}
		kvs = []tfvarsKV{{"gpu_desired_size", s.gpuCount}, {"gpu_instance_types", []string{s.gpuInstance}},
			{"model_name", s.model.ID}, {"model_revision", s.model.Revision}, {"served_model_name", s.model.Served}}
	} else {
		// As a fresh Bedrock-only install records it: no GPU, the default model named explicitly.
		kvs = []tfvarsKV{{"gpu_desired_size", 0}, {"model_name", s.model.ID}, {"model_revision", s.model.Revision}, {"served_model_name", s.model.Served}}
	}

	path := filepath.Join(dir, "terraform.tfvars")
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text, err := rewriteTFVars(string(old), func(k string) bool { return drop[k] }, kvs)
	if err != nil {
		return env.fail("install settings", err.Error(), restartHint(env), "cannot edit the install's settings safely")
	}

	fmt.Fprintln(w)
	if tf.GPUDesired > 0 && !s.gpu {
		fmt.Fprintf(w, "  %s applying this removes the GPU nodes and the self-hosted model. `darkplum deploy` shows the plan before it changes anything.\n", sWarn("!"))
	}
	if c.DryRun {
		fmt.Fprintf(w, "%s\n%s\n%s\n", sHeader("settings (dry run — not saved)"), text, sSuccess("✓ dry run complete — nothing was changed"))
		return nil
	}
	if env.interactive {
		ok, err := env.prompt.Confirm("Save this change to the install?", true)
		if err != nil {
			return err
		}
		if !ok {
			return errAborted
		}
	}
	if err := os.WriteFile(path+".bak", old, 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(text)); err != nil {
		return err
	}
	if c.batch {
		return nil
	}
	fmt.Fprintf(w, "\n%s\n", sSuccess("✓ model hosting changed; every other setting is unchanged"))
	fmt.Fprintf(w, "  Next: %s to apply it\n", sCmd("darkplum deploy"))
	return nil
}

// rewriteTFVars removes the lines whose key drop reports, keeps every other line
// (comments included) byte for byte, and appends kvs. It then reads the result
// back: every untouched key must still have exactly the value it had, and every
// replaced key must read back as written. Anything it cannot be sure of (a value
// that spans lines, a heredoc, a line that is not `key = value`) is refused
// rather than edited, because editing around a multi-line value corrupts it.
func rewriteTFVars(text string, drop func(key string) bool, kvs []tfvarsKV) (string, error) {
	before := parseTFVars(text)
	var kept []string
	for n, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			kept = append(kept, line)
			continue
		}
		m := tfLineRe.FindStringSubmatch(line)
		if m == nil || strings.Contains(m[2], "<<") || bracketDepth(m[2]) != 0 {
			return "", fmt.Errorf("line %d is not a single-line setting; the settings cannot be edited safely", n+1)
		}
		if drop(m[1]) {
			continue
		}
		kept = append(kept, line)
	}
	out := strings.Join(kept, "\n") + "\n"
	replaced := map[string]bool{}
	for _, kv := range kvs {
		replaced[kv.Key] = true
		out += fmt.Sprintf("%s = %s\n", kv.Key, hclValue(kv.Value))
	}
	after := parseTFVars(out)
	for k, v := range before {
		if replaced[k] || drop(k) {
			continue
		}
		if after[k] != v {
			return "", fmt.Errorf("the setting %s would change; refusing to edit", k)
		}
	}
	for _, kv := range kvs {
		if after[kv.Key] != hclValue(kv.Value) {
			return "", fmt.Errorf("the setting %s does not read back as written; refusing to edit", kv.Key)
		}
	}
	return out, nil
}

// bracketDepth is the net count of unclosed [ and { outside quotes.
func bracketDepth(v string) int {
	depth, inStr := 0, false
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case inStr && c == '\\':
			i++
		case c == '"':
			inStr = !inStr
		case inStr:
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
		}
	}
	return depth
}

// webKeys are the settings of the private address.
var webKeys = map[string]bool{"web_domain": true, "web_hostname": true, "web_zone_id": true, "web_certificate_arn": true, "web_allowed_cidrs": true}

// firstVal is the first element of the list-or-string tfvars value at key.
func firstVal(raw map[string]string, key string) string {
	if v := tfStrings(raw[key]); len(v) > 0 {
		return v[0]
	}
	return ""
}

// currentWeb is the address the install has now, as chooseWeb reads it.
func currentWeb(raw map[string]string) (domain, host string) {
	domain, host = firstVal(raw, "web_domain"), firstVal(raw, "web_hostname")
	if host == "" && domain != "" {
		host = "darkplum." + domain
	}
	return domain, host
}

// changesSettings: on an existing install, does a flag ask for a change to one
// setting? The flags that merely restate the install (--domain, --mode, --model
// equal to what it has) do not, so a script that passes them on every run keeps
// the old behaviour.
func (c *InitCmd) changesSettings(raw map[string]string) bool {
	return c.MaxModelLen != nil || c.SemanticRouter != "" || c.changesHosting(raw) || c.changesWeb(raw)
}

// currentGPUInstance is the GPU type the install has: its own, else the default of
// its model.
func currentGPUInstance(raw map[string]string) string {
	if v := firstVal(raw, "gpu_instance_types"); v != "" {
		return v
	}
	if m, ok := catalogFor(firstVal(raw, "model_name")); ok {
		return m.GPUType
	}
	return defaultGPUInstance
}

// dropRestatedFlags clears the web flags that only repeat what the install has, so
// they are neither a change nor re-checked (a --zone-id equal to the install's would
// otherwise be looked up as a name to claim, against its own record).
func (c *InitCmd) dropRestatedFlags(raw map[string]string) {
	domain, host := currentWeb(raw)
	if c.Hostname != "" && normalizeDNSName(c.Hostname) == host && domain != "" {
		c.Hostname = ""
	}
	if c.ZoneID != "" && c.ZoneID == firstVal(raw, "web_zone_id") {
		c.ZoneID = ""
	}
	if c.CertificateARN != "" && c.CertificateARN == firstVal(raw, "web_certificate_arn") {
		c.CertificateARN = ""
	}
}

func (c *InitCmd) changesHosting(raw map[string]string) bool {
	n, _ := strconv.Atoi(strings.TrimSpace(raw["gpu_desired_size"]))
	gpu := n > 0
	if c.Mode == "bedrock" {
		return gpu
	}
	if c.Mode == "gpu" && !gpu {
		return true
	}
	if !gpu && c.Model != "" {
		return true // adds a self-hosted model
	}
	if !gpu {
		return false // --gpu-count, --gpu-instance, --model-revision mean nothing without one
	}
	if c.Model != "" && (c.Model != firstVal(raw, "model_name") || (c.ModelRevision != "" && c.ModelRevision != firstVal(raw, "model_revision"))) {
		return true
	}
	if c.Model == "" && c.ModelRevision != "" && c.ModelRevision != firstVal(raw, "model_revision") {
		return true
	}
	if c.GPUInstance != "" && c.GPUInstance != currentGPUInstance(raw) {
		return true
	}
	return c.gpuCountSet && c.GPUCount != n
}

func (c *InitCmd) changesWeb(raw map[string]string) bool {
	if c.AllowedCIDRs != "" || c.Hostname != "" || c.ZoneID != "" || c.CertificateARN != "" {
		return true // (dropRestatedFlags already cleared the ones that repeat the install)
	}
	// --domain alone is also what a fresh install and "Start over" take (and what
	// --yes requires), so it counts only when it moves an address the install has.
	prev, _ := currentWeb(raw)
	return c.Domain != "" && prev != "" && normalizeDNSName(c.Domain) != prev
}

// movesAddress: would the web flags change the name, zone or certificate the
// install already has (or give it one)? That creates or abandons DNS and
// certificates, so a script may not do it as a side effect of a flag.
func (c *InitCmd) movesAddress(raw map[string]string) bool {
	prevDomain, prevHost := currentWeb(raw)
	domain := normalizeDNSName(c.Domain)
	if domain == "" {
		domain = prevDomain
	}
	host := deriveWebHost(c.Hostname, domain, prevDomain, prevHost)
	return domain != prevDomain || host != prevHost ||
		(c.ZoneID != "" && c.ZoneID != firstVal(raw, "web_zone_id")) ||
		(c.CertificateARN != "" && c.CertificateARN != firstVal(raw, "web_certificate_arn"))
}

// ignoredFlags names each flag that was given on an existing install and was not
// applied, with why; none is dropped silently.
func (c *InitCmd) ignoredFlags(raw map[string]string, tf tfvarsInfo, hosting, web bool) []string {
	var out []string
	add := func(f, why string) { out = append(out, f+": "+why) }
	gpu := tf.GPUDesired > 0
	if c.Profile != "" && c.Profile != tf.Profile {
		add("--profile", "ignored; the install uses "+orDefault(tf.Profile, "the default credential chain"))
	}
	if c.Throwaway {
		add("--throwaway", "ignored; it is decided when the install is made")
	}
	if c.Domain != "" && !web {
		prev, _ := currentWeb(raw)
		if prev == "" {
			add("--domain", "ignored; the install has no private address yet (add one from the menu of `darkplum init` at a terminal)")
		}
	}
	if !hosting && !gpu {
		if c.gpuCountSet {
			add("--gpu-count", "ignored; the install has no self-hosted model (add one with --mode gpu)")
		}
		if c.GPUInstance != "" {
			add("--gpu-instance", "ignored; the install has no self-hosted model (add one with --mode gpu)")
		}
		if c.ModelRevision != "" {
			add("--model-revision", "ignored; the install has no self-hosted model (add one with --mode gpu)")
		}
	}
	return out
}

// applyFlagChanges applies each setting a flag names to the existing install, and
// nothing else. A flag is the operator's explicit choice, so it is not asked about
// again (the same as a fresh install, where --semantic-router on asks nothing);
// at a terminal, turning the router on keeps its y/N. Every refusal is decided
// before anything is written; if a later step fails the earlier ones are put back.
func (c *InitCmd) applyFlagChanges(env *initEnv, dir string, raw map[string]string) error {
	w := env.out
	path := filepath.Join(dir, "terraform.tfvars")
	tf, err := readTFVars(path)
	if err != nil {
		return env.fail("install settings", firstLine(err.Error()), restartHint(env), "cannot read the install's settings")
	}
	in, oerr := install.OpenDir(dir, c.ClusterName)
	var rec install.Record
	if oerr == nil {
		rec, _ = in.Load()
	}
	if rec.Region != "" && c.Region != "" && c.Region != rec.Region {
		return env.fail("region", c.Region, "the install is in "+rec.Region+" and cannot move; create a new install for another region", "the region of an existing install cannot change")
	}

	hosting, web, router := c.changesHosting(raw), c.changesWeb(raw), c.SemanticRouter != ""
	if web && !env.interactive && c.movesAddress(raw) {
		what, hint := "a flag would change the address this install has", "change it from the menu of `darkplum init` at a terminal"
		if !hasWebAddress(raw) {
			what, hint = "a flag would give this install a private address", "add it from the menu of `darkplum init` at a terminal"
		}
		return env.fail("private address", what,
			"a script may not move the address as a side effect (it creates or abandons DNS and certificates); "+hint+". --force would redo ALL settings from fresh defaults",
			"refusing to change the private address from a script")
	}
	if web && !hasWebAddress(raw) && c.Domain == "" && !env.interactive {
		return env.fail("domain", "not given", "this install has no private address; add one from the menu of `darkplum init` at a terminal", "--domain is required")
	}
	for _, m := range c.ignoredFlags(raw, tf, hosting, web) {
		fmt.Fprintf(w, "  %s %s\n", sWarn("!"), m)
	}

	n := 0
	for _, b := range []bool{hosting, web, router, c.MaxModelLen != nil} {
		if b {
			n++
		}
	}
	c.batch = n > 1
	defer func() { c.batch, c.keepModel = false, false }()

	// Model-keeping: a hosting flag that does not name the model keeps the install's.
	if hosting && tf.GPUDesired > 0 && c.Model == "" && c.ModelRevision == "" && c.Mode != "bedrock" {
		c.keepModel = true
	} else if hosting && tf.GPUDesired > 0 && c.Model == "" {
		c.Model = firstVal(raw, "model_name")
		if c.ModelRevision == "" {
			c.ModelRevision = firstVal(raw, "model_revision")
		}
		if c.GPUInstance == "" {
			c.GPUInstance = firstVal(raw, "gpu_instance_types")
		}
	}

	oldTF, rerr := os.ReadFile(path)
	if rerr != nil {
		return rerr
	}
	oldRec := rec
	var done []string
	// restore puts the settings and the record back as they were. It says what it
	// could not: what is still changed, never "nothing kept" when something stayed.
	restore := func() (lines []string) {
		if c.DryRun {
			return nil
		}
		if oerr == nil {
			if cur, err := in.Load(); err == nil && cur.CreatedZoneID != oldRec.CreatedZoneID {
				// A hosted zone that was created is already recorded and cannot be un-made here.
				return []string{sWarn("!") + " the hosted zone " + cur.CreatedZoneID + " was created and recorded, so the changes already made were left in place: " + strings.Join(done, ", ") + ". Run `darkplum init` to review them"}
			}
		}
		if cur, err := os.ReadFile(path); err != nil || string(cur) != string(oldTF) {
			if err := writeFileAtomic(path, oldTF); err != nil {
				lines = append(lines, sWarn("!")+" could not put the install's settings back ("+firstLine(err.Error())+"): terraform.tfvars in the install's workspace still holds the changes made so far ("+strings.Join(done, ", ")+")")
			}
		}
		if oerr == nil {
			if cur, err := in.Load(); err == nil && !reflect.DeepEqual(cur, oldRec) {
				if err := in.Save(oldRec); err != nil {
					lines = append(lines, sWarn("!")+" could not put the install record back ("+firstLine(err.Error())+"): the semantic router setting is still changed")
				}
			}
		}
		if len(lines) == 0 && len(done) > 0 {
			lines = append(lines, sDim("none of the requested changes was kept"))
		}
		return lines
	}
	fail := func(err error) error {
		for _, l := range restore() {
			fmt.Fprintf(w, "  %s\n", l)
		}
		return err
	}

	// The side-effect-free steps first; the address (which can create a zone) last.
	if hosting {
		if err := c.changeHosting(env, dir, tf); err != nil {
			return fail(err)
		}
		done = append(done, "model hosting")
	}
	if c.MaxModelLen != nil {
		if err := c.changeModelLen(env, dir); err != nil {
			return fail(err)
		}
		done = append(done, "model context")
	}
	if router {
		if err := c.changeRouter(env, dir, rec); err != nil {
			return fail(err)
		}
		if oerr == nil {
			if now, err := in.Load(); err == nil && now.SemanticRouter != rec.SemanticRouter {
				done = append(done, "semantic router")
			}
		}
	}
	if web {
		if err := c.mergeWeb(env, dir); err != nil {
			return fail(err)
		}
		done = append(done, "private address")
	}
	if c.batch && !c.DryRun && len(done) > 0 {
		fmt.Fprintf(w, "\n%s\n", sSuccess("✓ changed "+strings.Join(done, ", ")+"; every other setting is unchanged"))
		fmt.Fprintf(w, "  Next: %s to apply it\n", sCmd("darkplum deploy"))
	}
	return nil
}

func hasWebAddress(raw map[string]string) bool {
	d, _ := currentWeb(raw)
	return d != ""
}
