package manifests

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"
)

func TestQwen38RuntimeFitsSingleL40SAndPreservesIsolation(t *testing.T) {
	plan, err := GPU(k8s(t), GPUInputs{
		MaxModelLen: 32768, ModelName: "Qwen/Qwen3.8-27B-FP8", ModelRevision: strings.Repeat("a", 40), ServedModelName: "qwen-3.8-27b",
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := find(plan.Workload, "Deployment", "vllm-inference")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range containers(d) {
		if !strings.Contains(str(c["image"]), "v0.34.0@sha256:") {
			t.Errorf("%s uses incompatible runtime %v", c["name"], c["image"])
		}
		if str(c["name"]) == "vllm" {
			if dig(c, "resources", "requests", "memory") != "40Gi" || dig(c, "resources", "limits", "memory") != "56Gi" {
				t.Error("host RAM must accommodate the 31 GB checkpoint on a 64 GiB node")
			}
			if dig(c, "resources", "limits", "nvidia.com/gpu") != "1" {
				t.Error("model must fit one GPU")
			}
			if c["startupProbe"] == nil {
				t.Error("large model loading must not trigger liveness restarts")
			}
		}
	}
	if dig(d, "spec", "template", "spec", "automountServiceAccountToken") != false {
		t.Error("inference must not receive Kubernetes credentials")
	}
	b, _ := json.Marshal(d)
	for _, want := range []string{`"--max-model-len","32768"`, "--reasoning-parser", "qwen3_coder", "80Gi", "safetensors", "qwen-3.8-27b", "Recreate"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("runtime lacks %s", want)
		}
	}
	for _, bad := range []string{"--disable-log-requests", "--enable-log-requests", "--trust-remote-code", "PLACEHOLDER_"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("runtime contains %s", bad)
		}
	}
}

func TestModelProfileLeavesExistingModelsUnchanged(t *testing.T) {
	plan, err := GPU(k8s(t), GPUInputs{MaxModelLen: 8192, ModelName: "Qwen/Qwen2.5-7B-Instruct", ModelRevision: "main", ServedModelName: "qwen"})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := find(plan.Workload, "Deployment", "vllm-inference")
	before, _ := json.Marshal(d)
	if err := ApplyModelProfile(fstest.MapFS{}, d, "Qwen/Qwen2.5-7B-Instruct"); err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(d)
	if string(before) != string(after) {
		t.Error("Qwen-specific settings must not change other models")
	}
}

func TestDefaultVLLMUsesModernCLIWithoutPromptLogging(t *testing.T) {
	plan, err := GPU(k8s(t), GPUInputs{MaxModelLen: 8192, ModelName: "mistralai/Mistral-7B-Instruct-v0.3", ModelRevision: "main", ServedModelName: "mistral-7b"})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := find(plan.Workload, "Deployment", "vllm-inference")
	for _, c := range containers(d) {
		if !strings.Contains(str(c["image"]), "vllm/vllm-openai:v0.34.0@sha256:") {
			t.Errorf("%s did not upgrade to the pinned runtime", c["name"])
		}
		if str(c["name"]) != "vllm" {
			continue
		}
		args := c["args"].([]any)
		if len(args) == 0 || args[0] != "/model" || c["command"] != nil {
			t.Error("use the image's vllm serve entrypoint with a positional model")
		}
		for _, a := range args {
			switch str(a) {
			case "--model", "--disable-log-requests", "--enable-log-requests", "--trust-remote-code":
				t.Errorf("incompatible or unsafe startup argument %s", a)
			}
		}
	}
}
