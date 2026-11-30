package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// Matches Terraform's default for installs created before this setting existed.
const defaultMaxModelLen = 8192

// changeModelLen changes only the default model's context limit. It does not
// reselect the model, its revision, GPU type, node count or cloud resources.
func (c *InitCmd) changeModelLen(env *initEnv, dir string) error {
	path := filepath.Join(dir, "terraform.tfvars")
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if parseTFVars(string(old))["model_max_len"] == strconv.Itoa(*c.MaxModelLen) {
		fmt.Fprintln(env.out, sDim("model context unchanged"))
		return nil
	}
	text, err := rewriteTFVars(string(old), func(k string) bool { return k == "model_max_len" }, []tfvarsKV{{"model_max_len", *c.MaxModelLen}})
	if err != nil {
		return env.fail("install settings", err.Error(), restartHint(env), "cannot edit the install's settings safely")
	}
	if c.DryRun {
		fmt.Fprintf(env.out, "model context: %d tokens (dry run — not saved)\n", *c.MaxModelLen)
		return nil
	}
	if err := writeFileAtomic(path, []byte(text)); err != nil {
		return err
	}
	if !c.batch {
		fmt.Fprintf(env.out, "%s\n", sSuccess(fmt.Sprintf("✓ model context set to %d tokens; every other setting is unchanged", *c.MaxModelLen)))
		fmt.Fprintf(env.out, "  Next: %s to apply it (restarts the default model)\n", sCmd("darkplum deploy"))
	}
	return nil
}
