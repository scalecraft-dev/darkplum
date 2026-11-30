package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
)

func TestInitModelLenFlag(t *testing.T) {
	var cli CLI
	p, err := kong.New(&cli)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Parse([]string{"init", "--max-model-len", "32768", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if cli.Init.MaxModelLen == nil || *cli.Init.MaxModelLen != 32768 {
		t.Fatal("context flag did not parse")
	}
}

func TestInitModelLenPersistsWithoutReselectingModel(t *testing.T) {
	for _, prior := range []string{"", "model_max_len = 16384\n"} {
		dir, path := existingDir(t, gpuInstallTF+prior)
		env, out := testEnv(t, nil, nil, "-") // no cloud or Hugging Face access needed
		c := existingCmd(dir)
		n := 32768
		c.Yes, c.MaxModelLen = true, &n
		if err := c.execute(env); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		got := readFile(t, path)
		if !strings.Contains(got, "model_max_len = 32768\n") || strings.Count(got, "model_max_len") != 1 {
			t.Fatalf("context not persisted once: %s", got)
		}
		if strings.TrimSpace(strings.ReplaceAll(got, "model_max_len = 32768\n", "")) != strings.TrimSpace(gpuInstallTF) {
			t.Fatalf("another setting changed: %s", got)
		}
		if readFile(t, path+".bak") != gpuInstallTF+prior {
			t.Fatal("previous settings not backed up")
		}
		c = existingCmd(dir)
		c.Yes, c.MaxModelLen = true, &n
		if err := c.execute(env); err != nil || readFile(t, path) != got {
			t.Fatalf("repeat changed settings or failed: %v", err)
		}
	}
}

func TestInitModelLenDryRunAndInvalidValues(t *testing.T) {
	for _, n := range []int{0, -1, 32768} {
		dir, path := existingDir(t, gpuInstallTF)
		env, _ := testEnv(t, nil, nil, "-")
		c := existingCmd(dir)
		c.Yes, c.DryRun, c.MaxModelLen = true, true, &n
		err := c.execute(env)
		if (err == nil) != (n > 0) {
			t.Fatalf("len %d: %v", n, err)
		}
		if readFile(t, path) != gpuInstallTF {
			t.Fatal("settings changed")
		}
		if _, err := os.Stat(path + ".bak"); err == nil {
			t.Fatal("dry run or invalid flag wrote a backup")
		}
	}
}

func TestInitModelLenNewInstallAndHostingChanges(t *testing.T) {
	dir := t.TempDir()
	env, out := testEnv(t, newFakeCloud(), nil, "-")
	c := yesCmd(dir, func(c *InitCmd) { n := 32768; c.MaxModelLen = &n; c.Mode = "gpu" })
	if err := c.execute(env); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "terraform.tfvars")), "model_max_len = 32768") {
		t.Fatal("new install lost context setting")
	}

	dir, path := existingDir(t, gpuInstallTF+"model_max_len = 32768\n")
	env, out = testEnv(t, newFakeCloud(), nil, "-")
	c = existingCmd(dir)
	c.Yes, c.GPUCount = true, 3
	if err := c.execute(env); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(readFile(t, path), "model_max_len = 32768") {
		t.Fatal("hosting change reset context setting")
	}
}
