package manifests

import (
	"fmt"
	"io/fs"

	"sigs.k8s.io/yaml"
)

// ApplyModelProfile selects the same model settings for init/deploy and models add.
// Profiles are embedded, reviewed configuration, never downloaded model code.
func ApplyModelProfile(k8s fs.FS, d Object, model string) error {
	if model != "Qwen/Qwen3.8-27B-FP8" {
		return nil
	}
	raw, err := fs.ReadFile(k8s, "model-profiles/qwen3.8-27b-fp8.yaml")
	if err != nil {
		return err
	}
	var profile struct {
		ExtraArgs     []string `json:"extraArgs"`
		MemoryRequest string   `json:"memoryRequest"`
		MemoryLimit   string   `json:"memoryLimit"`
		ModelStorage  string   `json:"modelStorage"`
	}
	if err := yaml.UnmarshalStrict(raw, &profile); err != nil {
		return fmt.Errorf("Qwen3.8 runtime profile: %w", err)
	}
	found := map[string]bool{}
	for _, c := range containers(d) {
		name := str(c["name"])
		if name != "vllm" && name != "model-download" {
			continue
		}
		found[name] = true
		if name != "vllm" {
			continue
		}
		args, _ := c["args"].([]any)
		for _, a := range profile.ExtraArgs {
			args = append(args, a)
		}
		c["args"] = args
		resources, _ := c["resources"].(map[string]any)
		for kind, memory := range map[string]string{"requests": profile.MemoryRequest, "limits": profile.MemoryLimit} {
			values, ok := resources[kind].(map[string]any)
			if !ok {
				return fmt.Errorf("%s: missing vLLM resource %s", d.Key(), kind)
			}
			values["memory"] = memory
		}
		// Loading a 31 GB checkpoint and compiling kernels can take longer
		// than the small-model liveness delay. Only probe liveness after start.
		c["startupProbe"] = map[string]any{
			"httpGet":       map[string]any{"path": "/health", "port": 8000},
			"periodSeconds": 10, "failureThreshold": 180,
		}
	}
	volumes, _ := dig(d, "spec", "template", "spec", "volumes").([]any)
	for _, v := range volumes {
		volume, _ := v.(map[string]any)
		if str(volume["name"]) == "model-storage" {
			empty, ok := volume["emptyDir"].(map[string]any)
			if !ok {
				return fmt.Errorf("%s: missing model-storage emptyDir", d.Key())
			}
			empty["sizeLimit"] = profile.ModelStorage
			found["model-storage"] = true
		}
	}
	for _, name := range []string{"vllm", "model-download", "model-storage"} {
		if !found[name] {
			return fmt.Errorf("%s: Qwen3.8 profile cannot find %s", d.Key(), name)
		}
	}
	return Check([]Object{d}, map[string]string{})
}
