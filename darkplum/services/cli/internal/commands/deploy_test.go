package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/scalecraft-dev/darkplum/cli/internal/iamcheck"
	"github.com/scalecraft-dev/darkplum/cli/internal/manifests"
	"github.com/scalecraft-dev/darkplum/cli/internal/mirror"
	"github.com/scalecraft-dev/darkplum/cli/internal/release"
	"github.com/scalecraft-dev/darkplum/cli/internal/verify"
)

func TestDeployFreshBedrockOnlyInstallOrder(t *testing.T) {
	h := newDeployHarness(t, 0)
	if err := h.run(); err != nil {
		t.Fatalf("%v\n%s\n%s", err, h.out.String(), h.tl)
	}
	tl := h.tl
	order := []string{
		"verify images",           // nothing is written before the images verify
		"terraform init",          //
		"terraform state list",    // log group adoption reads the state first
		"terraform plan",          //
		"terraform apply",         //
		"terraform output -json",  // outputs are read ONCE, after apply
		"mirror images us-east-2", //
		"apply -f -",              // namespaces, policies, identities
		"create -f -",             // darkplum-auth and the user-hmac key
		"rollout status deployment/darkplum-api",
		"rollout status deployment/darkplum-gateway",
		"rollout status deployment/darkplum-web",
		"iam simulate",
	}
	prev := -1
	for _, step := range order {
		i := tl.first(step)
		if i < 0 {
			t.Fatalf("step %q never happened:\n%s", step, tl)
		}
		if i < prev {
			t.Errorf("step %q happened before an earlier step (index %d < %d):\n%s", step, i, prev, tl)
		}
		prev = i
	}
	if n := tl.count("terraform output"); n != 1 {
		t.Errorf("terraform output was read %d times, want once", n)
	}

	// Policies before any workload; secrets before the api; the api (schema owner) before the gateway.
	lists := h.appliedLists()
	sawWorkload := false
	for _, kinds := range lists {
		for _, k := range kinds {
			if strings.HasPrefix(k, "Deployment/") {
				sawWorkload = true
			}
			if strings.HasPrefix(k, "NetworkPolicy/") && sawWorkload {
				t.Errorf("%s applied after a workload started: %v", k, lists)
			}
		}
	}
	if tl.first("create -f -") > tl.first("rollout status deployment/darkplum-api") {
		t.Error("the auth secret was created after the api rolled out")
	}
	if tl.first("rollout status deployment/darkplum-api") > tl.first("rollout status deployment/darkplum-gateway") {
		t.Error("gateway rolled out before the api")
	}
	// Bedrock-only: nothing about GPUs.
	if tl.count("nvidia") != 0 || tl.count("vllm-inference")-tl.count("get svc vllm-inference") != 0 {
		t.Errorf("a Bedrock-only install touched the GPU model:\n%s", tl)
	}
	// The whole run is pinned and no secret value is in argv.
	h.k.assertClean("s3cr3t-db-pw")
	h.mustContain("Next: darkplum configure", "Darkplum is deployed")
	if h.writes() == 0 {
		t.Error("nothing was applied")
	}
	// The install record was written to the cluster.
	cm := false
	for _, c := range h.k.matching("apply -f -") {
		if strings.Contains(string(c.stdin), `"name":"darkplum-install"`) {
			cm = true
			if !strings.Contains(string(c.stdin), `"image-trust":"verified"`) || !strings.Contains(string(c.stdin), `"version":"1.2.3"`) || !strings.Contains(string(c.stdin), `"time":"`) {
				t.Errorf("darkplum-install = %s", c.stdin)
			}
		}
	}
	if !cm {
		t.Error("darkplum-install ConfigMap was not written")
	}
	// What `status` reads: ConfigMap keys and Deployment annotations.
	if !strings.Contains(h.out.String(), "image-trust verified") {
		t.Error("image trust not reported")
	}
	ann := h.k.matching("annotate deployment/darkplum-web")
	if len(ann) != 1 || !strings.Contains(ann[0].joined(), "darkplum.ai/image-trust=verified") || !strings.Contains(ann[0].joined(), "darkplum.ai/release-channel=release") {
		t.Errorf("annotations = %v", ann)
	}
	if rec, _ := h.in.Load(); rec.Bundle != "1.2.3" {
		t.Errorf("the install record does not remember the applied release: %q", rec.Bundle)
	}
}

func TestDeployWorkloadsRunTheMirroredDigests(t *testing.T) {
	h := newDeployHarness(t, 0)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, c := range h.k.matching("apply -f -") {
		for svc, ref := range h.images {
			if strings.Contains(string(c.stdin), `"image":"`+ref+`"`) {
				found[svc] = true
			}
		}
		if strings.Contains(string(c.stdin), "darkplum-gateway:latest") || strings.Contains(string(c.stdin), "PLACEHOLDER_") {
			t.Errorf("an unpatched manifest was applied: %s", c.stdin)
		}
	}
	if len(found) != 3 {
		t.Errorf("deployments applied with the mirrored digests: %v", found)
	}
}

func TestDeployNoInstallRunsNothing(t *testing.T) {
	// A fake aws/terraform/kubectl on PATH that leave a marker if anything starts them.
	bin := t.TempDir()
	marker := filepath.Join(bin, "ran")
	for _, tool := range []string{"aws", "terraform", "kubectl"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\necho "+tool+" >> '"+marker+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("DARKPLUM_HOME", t.TempDir())
	err := (&DeployCmd{}).Run(&Globals{Namespace: platformNS})
	if err == nil || !IsReported(err) {
		t.Fatalf("err = %v, want a reported refusal", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		b, _ := os.ReadFile(marker)
		t.Fatalf("started external programs with no install: %s", b)
	}
}

func TestDeployRefusesAnotherNamespace(t *testing.T) {
	if err := (&DeployCmd{}).Run(&Globals{Namespace: "elsewhere"}); err == nil {
		t.Fatal("deploy installs into darkplum-system only")
	}
}

func TestDeployPreflightFailureChangesNothing(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.checks = []checkResult{{name: "session lifetime", status: checkFail, detail: "12 min remaining", hint: "aws sso login"}}
	err := h.run()
	if !IsReported(err) {
		t.Fatalf("err = %v", err)
	}
	if h.tl.count("terraform") != 0 || h.writes() != 0 || h.tl.count("verify") != 0 {
		t.Errorf("a failed preflight went on:\n%s", h.tl)
	}
	h.mustContain("Nothing was changed")
}

func TestDeployBadSignaturesStopBeforeTerraform(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.resolveErr = reportedError{"1 of 3 images failed verification"}
	if err := h.run(); err == nil {
		t.Fatal("deployed unverified images")
	}
	if h.tl.count("terraform") != 0 || h.tl.count("mirror") != 0 || h.writes() != 0 {
		t.Errorf("a bad release changed something:\n%s", h.tl)
	}
}

func TestDeployExistingClusterInTheWrongAccountStopsBeforeTerraform(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.awsf.base.describeErr = nil
	h.awsf.base.caller = "999999999999" // credentials for another account
	err := h.run()
	if !IsReported(err) {
		t.Fatalf("err = %v", err)
	}
	if h.tl.count("terraform") != 0 || h.writes() != 0 {
		t.Errorf("went on under another account's credentials:\n%s", h.tl)
	}
	if h.tl.count("describe-cluster") != 0 {
		t.Error("another account's credentials must not even learn whether the cluster exists")
	}
}

func liveCluster(h *deployHarness) { h.awsf.base.describeErr = nil }

func webSvc(typ, scheme, host string) string {
	ann := map[string]string{}
	if scheme != "" {
		ann["service.beta.kubernetes.io/aws-load-balancer-scheme"] = scheme
	}
	b, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": ann},
		"spec":     map[string]any{"type": typ},
		"status":   map[string]any{"loadBalancer": map[string]any{"ingress": []any{map[string]any{"hostname": host}}}},
	})
	return string(b)
}

func TestDeployHardStopsOnAnInternetFacingWebService(t *testing.T) {
	for name, svc := range map[string]string{
		"internet-facing":               webSvc("LoadBalancer", "internet-facing", "abc.elb.us-east-2.amazonaws.com"),
		"LoadBalancer without a scheme": webSvc("LoadBalancer", "", "def.elb.us-east-2.amazonaws.com"),
		"internal LoadBalancer":         webSvc("LoadBalancer", "internal", "ghi.elb.us-east-2.amazonaws.com"),
	} {
		t.Run(name, func(t *testing.T) {
			h := newDeployHarness(t, 0)
			liveCluster(h)
			h.k.handlers = append([]skHandler{{"get svc darkplum-web", func([]string, []byte) ([]byte, error) { return []byte(svc), nil }}}, h.k.handlers...)
			err := h.run()
			if !IsReported(err) {
				t.Fatalf("err = %v", err)
			}
			if h.tl.count("terraform") != 0 || h.tl.count("mirror") != 0 || h.writes() != 0 {
				t.Errorf("the run went on past the hard stop:\n%s", h.tl)
			}
			h.mustContain("elb.us-east-2.amazonaws.com", "private load balancer", "Nothing was changed")
		})
	}
}

func TestDeployClusterInternalWebServiceIsFine(t *testing.T) {
	h := newDeployHarness(t, 0)
	liveCluster(h)
	h.k.handlers = append([]skHandler{{"get svc darkplum-web", func([]string, []byte) ([]byte, error) { return []byte(webSvc("ClusterIP", "", "")), nil }}}, h.k.handlers...)
	if err := h.run(); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
}

func TestDeployInspectionFailureIsNotAssumedHealthy(t *testing.T) {
	h := newDeployHarness(t, 0)
	liveCluster(h)
	h.k.handlers = append([]skHandler{{"get svc darkplum-web", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: error: You must be logged in to the server (Unauthorized)")
	}}}, h.k.handlers...)
	if !IsReported(h.run()) {
		t.Fatal("must stop")
	}
	if h.tl.count("terraform") != 0 {
		t.Error("terraform ran although the live web service could not be inspected")
	}
}

func TestDeployPlanThatDeletesNeedsApproval(t *testing.T) {
	plan := `{"resource_changes":[
		{"address":"module.rds.aws_db_instance.this","change":{"actions":["delete","create"]}},
		{"address":"module.ecr.aws_ecr_repository.this[\"api\"]","change":{"actions":["delete"]}},
		{"address":"module.vpc.aws_vpc.this","change":{"actions":["no-op"]}},
		{"address":"module.eks.aws_eks_cluster.this","change":{"actions":["update"]}}]}`
	t.Run("non-interactive without the flag", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.tf.planJSON = plan
		if !IsReported(h.run()) {
			t.Fatal("applied a destructive plan nobody approved")
		}
		if h.tf.ran("apply") {
			t.Error("apply ran")
		}
		h.mustContain("module.rds.aws_db_instance.this", "replace", "delete", "ecr_repository")
		if strings.Contains(h.out.String(), "module.vpc.aws_vpc.this") || strings.Contains(h.out.String(), "aws_eks_cluster.this") {
			t.Error("harmless changes were listed as destructive")
		}
	})
	t.Run("--confirm-plan approves", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.tf.planJSON = plan
		h.env.flags.ConfirmPlan = true
		if err := h.run(); err != nil {
			t.Fatalf("%v\n%s", err, h.out.String())
		}
		if !h.tf.ran("apply") {
			t.Error("apply did not run")
		}
	})
	t.Run("interactive yes", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.tf.planJSON = plan
		h.env.interactive = true
		h.env.confirm = func(string) bool { return true }
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("interactive no", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.tf.planJSON = plan
		h.env.interactive = true
		h.env.confirm = func(string) bool { return false }
		if !IsReported(h.run()) || h.tf.ran("apply") {
			t.Fatal("a refusal at the prompt must stop")
		}
	})
	t.Run("plan file is applied, not a fresh plan", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
		var planOut, applyArg string
		for _, c := range h.tf.cmds {
			if c[0] == "plan" {
				for _, a := range c {
					if strings.HasPrefix(a, "-out=") {
						planOut = strings.TrimPrefix(a, "-out=")
					}
				}
			}
			if c[0] == "apply" {
				applyArg = c[len(c)-1]
				for _, a := range c {
					if a == "-auto-approve" {
						t.Error("apply must use the reviewed plan file, never -auto-approve on a fresh plan")
					}
				}
			}
		}
		if planOut == "" || planOut != applyArg {
			t.Errorf("plan wrote %q, apply used %q", planOut, applyArg)
		}
		if _, err := os.Stat(planOut); err == nil {
			t.Error("the plan file was left behind")
		}
	})
	t.Run("a plan with only creates asks nothing", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestParseOutputsRequiresEveryKey(t *testing.T) {
	if _, err := parseOutputs([]byte(outputsJSON(1, nil))); err != nil {
		t.Fatal(err)
	}
	required := []string{"cluster_name", "provider_region", "vpc_cidr", "cluster_service_cidr", "database_url", "inference_region",
		"bedrock_model_filter", "gpu_desired_size", "image_repositories", "gateway_role_arn", "bedrock_invoke_arns",
		"model_name", "model_revision", "served_model_name", "model_max_len"}
	for _, key := range required {
		for how, mut := range map[string]func(map[string]any){
			"absent": func(v map[string]any) { delete(v, key) },
			"null":   func(v map[string]any) { v[key] = nil },
		} {
			if _, err := parseOutputs([]byte(outputsJSON(1, mut))); err == nil {
				t.Errorf("%s %s: accepted (no defaults allowed)", key, how)
			}
		}
	}
	// The model outputs matter only when a GPU model is deployed.
	if _, err := parseOutputs([]byte(outputsJSON(0, func(v map[string]any) { delete(v, "model_name") }))); err != nil {
		t.Errorf("a Bedrock-only install does not need model outputs: %v", err)
	}
	// An empty string filter is a value; an empty output set is not.
	if o, err := parseOutputs([]byte(outputsJSON(0, func(v map[string]any) { v["bedrock_model_filter"] = "" }))); err != nil || o.BedrockModelFilter != "" {
		t.Errorf("empty filter: %v", err)
	}
	// The region is different: it is set on every apply, so "" is a fault.
	if _, err := parseOutputs([]byte(outputsJSON(0, func(v map[string]any) { v["inference_region"] = "" }))); err == nil || !strings.Contains(err.Error(), "inference_region") {
		t.Errorf("an empty inference_region was accepted: %v", err)
	}
	if _, err := parseOutputs([]byte(`{}`)); err == nil {
		t.Error("{} accepted")
	}
	if _, err := parseOutputs([]byte(outputsJSON(0, func(v map[string]any) { delete(v["image_repositories"].(map[string]string), "web") }))); err == nil {
		t.Error("a missing web repository was accepted")
	}
}

func TestDeployMissingOutputStopsBeforeTheCluster(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.outputs = outputsJSON(0, func(v map[string]any) { delete(v, "gpu_desired_size") })
	if !IsReported(h.run()) {
		t.Fatal("deployed with an output missing")
	}
	if h.writes() != 0 || h.tl.count("mirror") != 0 {
		t.Errorf("went on:\n%s", h.tl)
	}
	h.mustContain("gpu_desired_size")
}

func TestDeployStateBackendOfAnotherInstallIsRefused(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.outputs = outputsJSON(0, func(v map[string]any) { v["cluster_name"] = "someone-elses" })
	if !IsReported(h.run()) || h.writes() != 0 {
		t.Fatal("applied against a state that describes another cluster")
	}
}

func TestDeployLogGroupAdoption(t *testing.T) {
	t.Run("state list fails: abort, nothing applied", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.tf.stateErr = &tfFailure{Cmd: "state", Stderr: "Error: error loading state: ExpiredToken: The security token included in the request is expired", Err: errors.New("exit status 1")}
		if !IsReported(h.run()) {
			t.Fatal("an unreadable state was treated as empty")
		}
		if h.tf.ran("plan") || h.tf.ran("import") || h.tf.ran("apply") {
			t.Error("went on after the state could not be read")
		}
	})
	t.Run("fresh backend: no state file is an empty state", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.tf.stateErr = &tfFailure{Cmd: "state", Stderr: "No state file was found!\n\nState management commands require a state file.", Err: errors.New("exit status 1")}
		if err := h.run(); err != nil {
			t.Fatalf("%v\n%s", err, h.out.String())
		}
	})
	t.Run("already in the state", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.tf.stateOut = "module.vpc.aws_vpc.this\n" + logGroupAddr + "\n"
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
		if planAdopts(h) || h.tl.count("logs describe-log-groups") != 0 {
			t.Error("looked for or imported a log group that is already managed")
		}
	})
	t.Run("kept from a previous install: the plan imports it", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.awsf.logGroups = "1\n"
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
		if h.tf.ran("import") {
			t.Error("ran `terraform import`, which fails on an empty state")
		}
		if !planAdopts(h) {
			t.Errorf("the plan does not adopt the log group: %v", h.tf.cmds)
		}
	})
	t.Run("nothing to adopt: the plan is not told to", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
		if planAdopts(h) {
			t.Error("asked the plan to import a log group that does not exist")
		}
	})
	t.Run("describe fails: abort", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.awsf.logErr = errors.New("ExpiredToken")
		if !IsReported(h.run()) || h.tf.ran("plan") {
			t.Fatal("a failed lookup was read as 'not there'")
		}
	})
	t.Run("the plan with the import fails: abort", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.awsf.logGroups = "1"
		h.tf.streamErr["plan"] = errors.New("boom")
		if !IsReported(h.run()) || h.tf.ran("apply") {
			t.Fatal("applied after a failed plan")
		}
	})
	t.Run("the plan would replace the kept group: refused even with --confirm-plan", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.awsf.logGroups = "1"
		h.env.flags.ConfirmPlan = true
		h.tf.planJSON = `{"resource_changes":[{"address":"` + logGroupAddr + `","change":{"actions":["delete","create"],"importing":{"id":"/aws/eks/dp-trial/cluster"}}}]}`
		if !IsReported(h.run()) || h.tf.ran("apply") {
			t.Fatalf("applied a plan that deletes the audit logs:\n%s", h.out.String())
		}
		if !strings.Contains(h.out.String(), "audit logs") {
			t.Errorf("the refusal does not say why:\n%s", h.out.String())
		}
	})
	t.Run("the group is already managed: a replacement still goes through the plan gate", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.tf.stateOut = "module.vpc.aws_vpc.this\n" + logGroupAddr + "\n"
		h.env.flags.ConfirmPlan = true
		h.tf.planJSON = `{"resource_changes":[{"address":"` + logGroupAddr + `","change":{"actions":["delete","create"]}}]}`
		if err := h.run(); err != nil {
			t.Fatalf("%v\n%s", err, h.out.String())
		}
		if !h.tf.ran("apply") {
			t.Error("--confirm-plan did not approve a change outside adoption")
		}
	})
	t.Run("the import is the only change: it is applied", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.awsf.logGroups = "1"
		h.tf.planJSON = `{"resource_changes":[{"address":"` + logGroupAddr + `","change":{"actions":["no-op"],"importing":{"id":"/aws/eks/dp-trial/cluster"}}}]}`
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
		if !h.tf.ran("apply") {
			t.Fatal("an import with nothing to change was read as no changes and never reached the state")
		}
	})
}

// planAdopts says whether the plan was asked to import the kept log group.
func planAdopts(h *deployHarness) bool {
	for _, c := range h.tf.cmds {
		if c[0] == "plan" && strings.Contains(strings.Join(c, " "), "-var adopt_eks_log_group=true") {
			return true
		}
	}
	return false
}

const boxedTFError = "\x1b[31m╷\x1b[0m\n\x1b[31m│\x1b[0m \x1b[1m\x1b[31mError: \x1b[0mInvalid for_each argument\n\x1b[31m│\x1b[0m \n\x1b[31m│\x1b[0m   on modules/ecr/main.tf line 30\n\x1b[31m╵\x1b[0m\n"

func TestTFFailureSaysWhatTerraformSaid(t *testing.T) {
	f := &tfFailure{Cmd: "output", Stderr: boxedTFError, Err: errors.New("exit status 1")}
	if got, want := firstLine(f.Error()), "terraform output: Error: Invalid for_each argument"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	var b strings.Builder
	printTFDiagnostic(&b, fmt.Errorf("wrapped: %w", f))
	if !strings.Contains(b.String(), "on modules/ecr/main.tf line 30") {
		t.Errorf("diagnostic lacks the rest of the message:\n%s", b.String())
	}
	if strings.Contains(b.String(), "Invalid for_each") {
		t.Errorf("diagnostic repeats the line the failure row shows:\n%s", b.String())
	}
	if strings.ContainsAny(b.String(), "╷╵") {
		t.Errorf("diagnostic keeps the box:\n%s", b.String())
	}
	warned := &tfFailure{Cmd: "init", Stderr: "╷\n│ Warning: Deprecated Parameter\n╵\n╷\n│ Error: Backend configuration changed\n╵\n", Err: errors.New("exit status 1")}
	if got, want := firstLine(warned.Error()), "terraform init: Error: Backend configuration changed"; got != want {
		t.Errorf("a warning ahead of the error: %q, want %q", got, want)
	}
	b.Reset()
	printTFDiagnostic(&b, errors.New("not terraform"))
	printTFDiagnostic(&b, &tfFailure{Cmd: "init", Stderr: "one line", Err: errors.New("x")})
	if b.Len() != 0 {
		t.Errorf("nothing more to show, printed:\n%s", b.String())
	}
}

func TestDeployNamesAnExpiredSessionAnywhereInTheDiagnostic(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.stateErr = &tfFailure{Cmd: "state", Stderr: "╷\n│ Error: Error acquiring the state lock\n│\n│ operation error S3: ExpiredToken: The security token included in the request is expired\n╵\n", Err: errors.New("exit status 1")}
	if !IsReported(h.run()) {
		t.Fatal("an unreadable state was treated as empty")
	}
	if !strings.Contains(h.out.String(), "aws sso login") {
		t.Errorf("no login hint for an expired session:\n%s", h.out.String())
	}
}

// The Go side and the shipped Terraform must name the same address: the state check
// and the plan gate read logGroupAddr, the import block writes to its own copy.
// `terraform test` cannot see this: a mocked plan cannot assert a planned import.
func TestImportBlockAdoptsTheLogGroupDeployChecks(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(terraformDir, "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	var block string
	for _, m := range regexp.MustCompile(`(?ms)^import \{\n(.*?)^\}`).FindAllSubmatch(b, -1) {
		if strings.Contains(string(m[1]), "adopt_eks_log_group") {
			block = string(m[1])
		}
	}
	if block == "" {
		t.Fatal("no import block in main.tf is gated by adopt_eks_log_group")
	}
	for _, want := range []string{
		`(?m)^\s*for_each\s*=\s*var\.adopt_eks_log_group\b`,
		`(?m)^\s*to\s*=\s*` + regexp.QuoteMeta(logGroupAddr) + `\s*$`,
		`(?m)^\s*id\s*=\s*"/aws/eks/\$\{var\.cluster_name\}/cluster"\s*$`,
	} {
		if !regexp.MustCompile(want).MatchString(block) {
			t.Errorf("the import block does not match %s:\n%s", want, block)
		}
	}
}

func TestDeployShowsTheWholeTerraformDiagnostic(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.stateErr = &tfFailure{Cmd: "state", Stderr: boxedTFError, Err: errors.New("exit status 1")}
	if !IsReported(h.run()) {
		t.Fatal("an unreadable state was treated as empty")
	}
	if !strings.Contains(h.out.String(), "on modules/ecr/main.tf line 30") {
		t.Errorf("the diagnostic did not reach the output:\n%s", h.out.String())
	}
}

func TestDeployApplyHeartbeatAndLogTee(t *testing.T) {
	h := newDeployHarness(t, 0)
	f, path := writeLogFile(t, h.in)
	h.env.out = newLockedWriter(io.MultiWriter(h.out, f))
	h.env.heartbeat = 10 * time.Millisecond
	h.tf.streamDelay = 120 * time.Millisecond
	h.tf.streamText["apply"] = "module.eks.aws_eks_cluster.this: Creating..."
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.out.String(), "terraform apply 0m00s") {
		t.Errorf("no heartbeat while apply was quiet:\n%s", h.out.String())
	}
	logged, _ := os.ReadFile(path)
	if !strings.Contains(string(logged), "module.eks.aws_eks_cluster.this: Creating...") {
		t.Errorf("terraform's output is not in the workspace log:\n%s", logged)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("log mode = %v", st.Mode().Perm())
	}
	if strings.Contains(string(logged), "s3cr3t-db-pw") {
		t.Error("a secret is in the log")
	}
}

func TestDeployExpiredSessionDuringApply(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.streamText["apply"] = "Error: ExpiredToken: The security token included in the request is expired"
	h.tf.streamErr["apply"] = errors.New("exit status 1")
	err := h.run()
	if !IsReported(err) {
		t.Fatalf("err = %v", err)
	}
	h.mustContain("aws sso login --profile acme", "re-run")
	if h.tl.count("terraform output") != 0 || h.writes() != 0 || h.tl.count("mirror") != 0 {
		t.Errorf("went on after the apply failed:\n%s", h.tl)
	}
	if rec, _ := h.in.Load(); rec.Bundle != "" {
		t.Error("the install claims a release that was never applied")
	}
}

func TestGPULaunchFailureSaysWhyAndTheWayForward(t *testing.T) {
	const prefix = "Error: waiting for EKS Node Group (x:x-gpu-inference) create: unexpected state 'CREATE_FAILED', wanted target 'ACTIVE'. last error: asg: AsgInstanceLaunchFailures: Could not launch On-Demand Instances. "
	const with = "\n  with module.node_groups.aws_eks_node_group.gpu,\n"
	for name, tc := range map[string]struct{ out, want string }{
		"quota":          {prefix + "VcpuLimitExceeded - You have requested more vCPU capacity" + with, "GPU vCPU quota is too low"},
		"old quota code": {prefix + "InstanceLimitExceeded - Your quota" + with, "GPU vCPU quota is too low"},
		"capacity":       {prefix + "InsufficientInstanceCapacity - We currently do not have" + with, "no capacity for these GPU nodes"},
		"other":          {prefix + "Something new" + with, "AWS would not launch the GPU nodes"},
	} {
		t.Run(name, func(t *testing.T) {
			if !gpuLaunchFailed(tc.out) {
				t.Fatal("not recognised")
			}
			got := gpuLaunchHint(tc.out)
			for _, want := range []string{tc.want, "its later steps did not run", "`darkplum init --mode bedrock`, then `darkplum deploy --confirm-plan`", "approves replacing the failed node group"} {
				if !strings.Contains(got, want) {
					t.Errorf("hint lacks %q: %s", want, got)
				}
			}
		})
	}
	// The system nodes host the platform: going to Bedrock would not help them.
	if gpuLaunchFailed("AsgInstanceLaunchFailures\n  with module.node_groups.aws_eks_node_group.cpu,\n") {
		t.Error("the CPU node group is not a GPU failure")
	}
	if gpuLaunchFailed("with module.node_groups.aws_eks_node_group.gpu, some other error") {
		t.Error("another failure on the GPU node group is not a launch failure")
	}
}

// A real failed apply takes this path: the row carries the hint, not "see the output above".
func TestDeployGPULaunchFailureReachesTheRow(t *testing.T) {
	h := newDeployHarness(t, 1)
	h.tf.streamText["apply"] = "Error: waiting: AsgInstanceLaunchFailures: VcpuLimitExceeded\n  with module.node_groups.aws_eks_node_group.gpu,\n"
	h.tf.streamErr["apply"] = errors.New("exit status 1")
	if !IsReported(h.run()) {
		t.Fatal("passed")
	}
	h.mustContain("GPU vCPU quota is too low", "darkplum init --mode bedrock")
}

func TestDeployStateLockHint(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.streamText["apply"] = "Error: Error acquiring the state lock\nLock Info:\n  ID: abc"
	h.tf.streamErr["apply"] = errors.New("exit status 1")
	_ = h.run()
	h.mustContain("force-unlock")
}

func TestDeployInterruptStopsCleanly(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.streamDelay = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	h.passChecks()
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	err := h.env.run(ctx)
	if err == nil {
		t.Fatal("an interrupted deploy reported success")
	}
	h.mustContain("interrupted")
	if h.tl.count("terraform output") != 0 {
		t.Error("went on after the interrupt")
	}
}

func TestDeployCarriesTheLiveModelList(t *testing.T) {
	gw := `{"spec":{"template":{"spec":{"containers":[{"name":"gateway","env":[{"name":"VLLM_UPSTREAMS","value":"qwen=http://vllm-qwen.darkplum-inference:8000"}]}]}}}}`
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"get deploy darkplum-gateway", func([]string, []byte) ([]byte, error) { return []byte(gw), nil }}}, h.k.handlers...)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	ok := false
	for _, c := range h.k.matching("apply -f -") {
		s := string(c.stdin)
		if strings.Contains(s, `"name":"darkplum-gateway"`) && strings.Contains(s, "qwen=http://vllm-qwen.darkplum-inference:8000") {
			ok = true
		}
	}
	if !ok {
		t.Error("the applied gateway dropped the models added with `darkplum models`")
	}
}

// The harness default is a cluster with no darkplum-system namespace. This is the
// other "nothing there yet": the namespace exists (a resume after the namespaces
// phase) but the objects do not, and the server names each object instead.
func TestDeployWithThePlatformNamespaceButNoObjects(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{
		{"get deploy darkplum-gateway", func([]string, []byte) ([]byte, error) {
			return nil, errors.New(`kubectl: Error from server (NotFound): deployments.apps "darkplum-gateway" not found`)
		}},
		{"get svc darkplum-web", func([]string, []byte) ([]byte, error) {
			return nil, errors.New(`kubectl: Error from server (NotFound): services "darkplum-web" not found`)
		}},
		{"get configmap darkplum-install", func([]string, []byte) ([]byte, error) {
			return nil, notFound("configmaps", "darkplum-install")
		}},
	}, h.k.handlers...)
	if err := h.run(); err != nil {
		t.Fatalf("%v\n%s", err, h.tl)
	}
	if strings.Contains(h.out.String(), "could not be read") {
		t.Errorf("treated a missing object as unreadable:\n%s", h.out.String())
	}
}

func TestCarriedUpstreamsWithoutThePlatformNamespace(t *testing.T) {
	k := newScriptKube(t).on("get deploy darkplum-gateway", "", errors.New(`kubectl: Error from server (NotFound): namespaces "darkplum-system" not found`))
	if v, err := carriedUpstreams(k.client(platformNS)); err != nil || v != "" {
		t.Fatalf("carriedUpstreams = %q, %v; want no models and no error", v, err)
	}
	if len(k.matching("get deploy darkplum-gateway")) != 1 {
		t.Error("the gateway was not read")
	}
}

func TestDeployUnreadableGatewayIsNotTreatedAsNoModels(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"get deploy darkplum-gateway", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: Unable to connect to the server: i/o timeout")
	}}}, h.k.handlers...)
	if !IsReported(h.run()) {
		t.Fatal("applied the gateway without knowing its models")
	}
	if h.writes() != 0 {
		t.Errorf("wrote to the cluster:\n%s", h.tl)
	}
}

func TestDeployKeepsInstalledOIDCAndSigningKey(t *testing.T) {
	h := newDeployHarness(t, 0)
	existing := secretJSON(map[string]string{
		"OIDC_ISSUER": "https://idp.example", "OIDC_CLIENT_ID": "cid", "OIDC_CLIENT_SECRET": "oidc-secret-value", "OIDC_REDIRECT_URL": "https://x/cb",
		"SESSION_SIGNING_KEY": "live-signing-key", "SECURE_COOKIES": "true"})
	h.k.handlers = append([]skHandler{{"get secret darkplum-auth", func([]string, []byte) ([]byte, error) { return []byte(existing), nil }}}, h.k.handlers...)
	h.k.on("patch secret darkplum-auth", "", nil)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	p := h.k.matching("patch secret darkplum-auth")
	if len(p) != 1 {
		t.Fatalf("patches = %d", len(p))
	}
	sd := stringData(t, p[0])
	if len(sd) != 1 || sd["SERVICE_KEY_SECRET"] == "" {
		t.Errorf("deploy rewrote %v of an installed darkplum-auth", sd)
	}
	h.k.assertClean("oidc-secret-value", "live-signing-key")
}

func TestDeployUnreadableUserHMACAbortsBeforeTheApi(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"get secret darkplum-user-hmac", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: error: You must be logged in to the server (Unauthorized)")
	}}}, h.k.handlers...)
	if !IsReported(h.run()) {
		t.Fatal("generated a new pseudonym key although the old one could not be read")
	}
	if h.tl.count("rollout status") != 0 || len(h.k.matching("create -f -")) > 1 {
		t.Errorf("went on:\n%s", h.tl)
	}
	for _, c := range h.k.matching("create -f -") {
		if strings.Contains(string(c.stdin), "user-hmac-key") {
			t.Error("created the user-hmac secret")
		}
	}
}

func TestDeployChecksTheRunningImageNotJustTheRollout(t *testing.T) {
	for _, svc := range release.Services {
		t.Run(svc, func(t *testing.T) {
			h := newDeployHarness(t, 0)
			h.imageID["darkplum-"+svc] = dpRegistry + "/dp-trial/darkplum-" + svc + "@sha256:" + strings.Repeat("0", 64)
			if !IsReported(h.run()) {
				t.Fatal("accepted pods running a different digest")
			}
			h.mustContain("not on the image that was mirrored")
		})
	}
}

func TestDeployWebRolloutIsWaitedForAndFailureShowsPods(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"rollout status deployment/darkplum-web", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: error: timed out waiting for the condition")
	}}}, h.k.handlers...)
	h.k.on("get events", "0s Warning Failed pod/darkplum-web-1 Failed to pull image", nil)
	h.k.on("logs p-new", "nginx: [emerg] bad config", nil)
	if !IsReported(h.run()) {
		t.Fatal("a web rollout that timed out passed")
	}
	h.mustContain("Failed to pull image", "bad config", "darkplum-web")
	if h.tl.count("iam simulate") != 0 {
		t.Error("the self-test ran on a platform that is not up")
	}
}

func TestDeployNodeArchitectureMismatchStopsBeforeAnythingIsApplied(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.nodeArch = "arm64"
	h.platforms = []string{"linux/amd64"}
	if !IsReported(h.run()) {
		t.Fatal("deployed images the nodes cannot run")
	}
	if h.tl.count("mirror") != 0 || h.writes() != 0 {
		t.Errorf("went on:\n%s", h.tl)
	}
	h.mustContain("linux/arm64", "exec format error")
}

func TestDeployWaitsForAReadyNodeThenTimesOut(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"get nodes -o json", func([]string, []byte) ([]byte, error) {
		return []byte(h.nodesJSON("amd64", false)), nil
	}}}, h.k.handlers...)
	if !IsReported(h.run()) {
		t.Fatal("no Ready node must fail")
	}
	if h.writes() != 0 || h.tl.count("mirror") != 0 {
		t.Error("went on without a node")
	}
	if h.clock.now().Sub(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) < 10*time.Minute {
		t.Error("gave up before 10 minutes")
	}
}

func TestDeploySessionRecheckedBeforeMirroring(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.session = checkResult{name: "session lifetime", status: checkFail, detail: "4 min remaining"}
	if !IsReported(h.run()) {
		t.Fatal("went on with a session about to expire")
	}
	if h.tl.count("mirror") != 0 || h.writes() != 0 {
		t.Errorf("went on:\n%s", h.tl)
	}
	if !h.tf.ran("apply") {
		t.Error("terraform should have finished before the later check")
	}
}

func TestDeployMirrorFailureStopsTheKubePhase(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.mirrorErr = errors.New("api: destination tag exists at a different digest")
	if !IsReported(h.run()) || h.writes() != 0 {
		t.Fatal("applied workloads after the images failed to mirror")
	}
}

func TestDeployWithGPUDeploysTheModelLastAndNeverWaitsForIt(t *testing.T) {
	h := newDeployHarness(t, 1)
	h.tf.outputs = outputsJSON(1, func(v map[string]any) { v["model_max_len"] = 32768 })
	// A context-only edit must apply the output even without resource changes.
	h.tf.planJSON = `{"resource_changes":[],"output_changes":{"model_max_len":{"actions":["update"],"before":8192,"after":32768}}}`
	if err := h.run(); err != nil {
		t.Fatalf("%v\n%s\n%s", err, h.out.String(), h.tl)
	}
	if !h.tf.ran("apply") {
		t.Fatal("output-only change was not applied")
	}
	tl := h.tl
	// Device plugin, then vLLM, strictly after the web rollout and before the self-test.
	gpuIdx := -1
	for i, kinds := range h.appliedLists() {
		for _, k := range kinds {
			if k == "DaemonSet/nvidia-device-plugin-daemonset" || strings.HasPrefix(k, "DaemonSet/") {
				gpuIdx = i
			}
		}
	}
	if gpuIdx < 0 {
		t.Fatalf("the device plugin was not applied: %v", h.appliedLists())
	}
	vllm := -1
	for i, c := range h.k.calls {
		if strings.Contains(string(c.stdin), `"name":"vllm-inference"`) {
			vllm = i
		}
	}
	if vllm < 0 {
		t.Fatal("vllm-inference was not applied")
	}
	if tl.first("iam simulate") < tl.last("vllm-inference") {
		t.Error("the self-test ran before the model was deployed")
	}
	// Never waits for the model: no rollout status on vllm.
	if tl.count("rollout status deployment/vllm") != 0 {
		t.Error("deploy blocked on the model loading")
	}
	// The model comes from the outputs, patched structurally.
	found := false
	for _, c := range h.k.calls {
		if strings.Contains(string(c.stdin), "Qwen/Qwen2.5-7B-Instruct") && strings.Contains(string(c.stdin), `"--max-model-len","32768"`) {
			found = true
		}
	}
	if !found {
		t.Error("the model from the outputs was not applied")
	}
	h.k.assertClean()
}

func TestDeployRecreatesAClusterIPVLLMService(t *testing.T) {
	h := newDeployHarness(t, 1)
	h.k.handlers = append([]skHandler{{"get svc vllm-inference", func([]string, []byte) ([]byte, error) { return []byte("172.20.5.9"), nil }}}, h.k.handlers...)
	h.k.on("delete svc vllm-inference", "", nil)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.tl.first("delete svc vllm-inference") < 0 || h.tl.first("delete svc vllm-inference") > h.tl.last("vllm-inference") {
		t.Errorf("the old ClusterIP Service must be deleted before the headless one is applied:\n%s", h.tl)
	}
	// And a headless one is left alone.
	h2 := newDeployHarness(t, 1)
	if err := h2.run(); err != nil {
		t.Fatal(err)
	}
	if h2.tl.count("delete svc") != 0 {
		t.Error("deleted a Service that is already headless")
	}
}

func TestDeployNoGPUIsDegradedExitThree(t *testing.T) {
	h := newDeployHarness(t, 1)
	h.gpuNode = func() bool { return false }
	h.env.flags.GPUWait = 2 * time.Minute
	err := h.run()
	code, ok := ExitCode(err)
	if !ok || code != 3 {
		t.Fatalf("err = %v, want exit status 3", err)
	}
	// The platform is complete and healthy.
	for _, d := range []string{"darkplum-api", "darkplum-gateway", "darkplum-web"} {
		if h.tl.first("rollout status deployment/"+d) < 0 {
			t.Errorf("%s was not rolled out", d)
		}
	}
	for _, c := range h.k.calls {
		if strings.Contains(string(c.stdin), `"name":"vllm-inference"`) && strings.Contains(string(c.stdin), `"kind":"Deployment"`) {
			t.Error("the model was deployed with nowhere to run")
		}
	}
	h.mustContain("Degraded", "Next: darkplum configure")
	if h.tl.count("iam simulate") != 1 {
		t.Error("the Layer 1 self-test still runs on a degraded install")
	}
	if strings.Contains(h.out.String(), "Nothing is half-applied") {
		t.Error("a degraded success was reported as a failure")
	}
}

func TestDeployLayer1(t *testing.T) {
	t.Run("a role that does not behave as configured fails the deploy", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.iamRep = iamcheck.Report{Checks: []iamcheck.Check{{Resource: "arn:x", Expect: "implicitDeny", Got: "allowed"}}}
		if !IsReported(h.run()) {
			t.Fatal("deploy passed with a gateway role wider than configured")
		}
		h.mustContain("expected implicitDeny, got allowed")
	})
	t.Run("IAM that cannot be asked is a warning, not a pass", func(t *testing.T) {
		h := newDeployHarness(t, 0)
		h.iamErr = &iamcheck.SimulationError{First: "AccessDenied: iam:SimulatePrincipalPolicy"}
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
		h.mustContain("allowlist was not verified")
	})
}

func TestDeployDevFlags(t *testing.T) {
	h := newDeployHarness(t, 0)
	for _, ch := range []string{release.Release, release.RC} {
		for _, f := range []DeployCmd{{ReleaseImages: "/x/release.json"}, {UnsignedImages: "gateway=a@sha256:" + strings.Repeat("a", 64)}} {
			h.env.manifest.Channel = ch
			h.env.flags = f
			if r := h.env.devFlagsRefusal(); r == nil || r.status != checkFail {
				t.Errorf("%s binary accepted %+v", ch, f)
			}
		}
	}
	h.env.manifest.Channel = release.Release
	h.env.flags = DeployCmd{}
	if r := h.env.devFlagsRefusal(); r != nil {
		t.Errorf("a release binary with no dev flags was refused: %+v", r)
	}
	// A dev build deploys nothing unless told which images.
	h.env.manifest = release.Manifest{Schema: 1, Channel: release.Dev, Version: "dev"}
	if r := h.env.devFlagsRefusal(); r == nil {
		t.Error("a dev build with no images was allowed to proceed")
	}
	h.env.flags = DeployCmd{ReleaseImages: "a", UnsignedImages: "b"}
	if r := h.env.devFlagsRefusal(); r == nil {
		t.Error("both dev flags at once were accepted")
	}
	h.env.flags = DeployCmd{UnsignedImages: "x"}
	if r := h.env.devFlagsRefusal(); r != nil {
		t.Error("a dev build with --unsigned-images was refused")
	}
}

func TestDeployDevUnsignedImagesAreParsedStrictlyAndMarked(t *testing.T) {
	d := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	ok := "gateway=reg.example/gw@" + d("a") + ",api=reg.example/api@" + d("b") + ",web=reg.example/web@" + d("c")
	h := newDeployHarness(t, 0)
	h.env.manifest = release.Manifest{Schema: 1, Channel: release.Dev, Version: "dev"}
	h.env.flags = DeployCmd{UnsignedImages: ok}
	v, err := h.env.realResolve(context.Background())
	if err != nil || !v.Valid() || !v.Unsigned() {
		t.Fatalf("%+v %v", v, err)
	}
	if v.Manifest().Images["api"].Digest != d("b") {
		t.Errorf("manifest = %+v", v.Manifest())
	}
	h.mustContain("UNSIGNED")
	for _, bad := range []string{
		"gateway=reg/gw:latest,api=reg/api@" + d("b") + ",web=reg/web@" + d("c"), // a tag, not a digest
		"gateway=reg/gw@" + d("a") + ",api=reg/api@" + d("b"),                    // web missing
		"gateway=reg/gw@sha256:abc,api=reg/api@" + d("b") + ",web=reg/web@" + d("c"),
		"evil=reg/gw@" + d("a") + ",api=reg/api@" + d("b") + ",web=reg/web@" + d("c"),
	} {
		h.env.flags = DeployCmd{UnsignedImages: bad}
		if _, err := h.env.realResolve(context.Background()); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// A release binary cannot reach Unverified at all.
	h.env.manifest = releaseManifest()
	h.env.flags = DeployCmd{UnsignedImages: ok}
	if r := h.env.devFlagsRefusal(); r == nil {
		t.Error("a release binary accepted --unsigned-images")
	}
}

func TestDeployRecordsUnsignedTrust(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.unsigned = true
	h.env.manifest.Channel = release.Dev
	h.env.manifest.Version = "dev"
	h.env.manifest.Commit = ""
	h.env.flags.UnsignedImages = "gateway=reg/gw@sha256:" + strings.Repeat("a", 64) // the resolve seam is faked; the flag only has to be present
	if err := h.run(); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	for _, c := range h.k.matching("apply -f -") {
		if strings.Contains(string(c.stdin), `"name":"darkplum-install"`) && !strings.Contains(string(c.stdin), `"image-trust":"unsigned"`) {
			t.Errorf("an unsigned install was recorded as signed: %s", c.stdin)
		}
	}
	if a := h.k.matching("annotate deployment/darkplum-api"); len(a) != 1 || !strings.Contains(a[0].joined(), "darkplum.ai/image-trust=unsigned") {
		t.Errorf("deployment annotations = %v", a)
	}
}

func TestDeployMinSessionDefaults(t *testing.T) {
	h := newDeployHarness(t, 0)
	if got := h.env.minSession(); got != 30 {
		t.Errorf("Bedrock-only needs %d minutes, want 30", got)
	}
	h2 := newDeployHarness(t, 1)
	if got := h2.env.minSession(); got != 90 {
		t.Errorf("a GPU install needs %d minutes, want 90", got)
	}
	h2.env.flags.MinSession = 45
	if got := h2.env.minSession(); got != 45 {
		t.Errorf("--min-session ignored: %d", got)
	}
}

func TestWebExposure(t *testing.T) {
	if webExposure(webSvc("ClusterIP", "", "")) != "" {
		t.Error("ClusterIP is not exposure")
	}
	if got := webExposure(webSvc("LoadBalancer", "internet-facing", "x.elb.amazonaws.com")); !strings.Contains(got, "internet-facing") || !strings.Contains(got, "x.elb.amazonaws.com") {
		t.Errorf("got %q", got)
	}
	if webExposure(`{"spec":{"type":"ClusterIP"},"metadata":{"annotations":{"service.beta.kubernetes.io/aws-load-balancer-scheme":"internet-facing"}}}`) == "" {
		t.Error("an internet-facing annotation counts as exposure")
	}
	if webExposure("not json") == "" {
		t.Error("an unreadable Service must not be treated as safe")
	}
}

func TestDestructiveChanges(t *testing.T) {
	got, err := destructiveChanges([]byte(`{"resource_changes":[
		{"address":"b","change":{"actions":["delete","create"]}},
		{"address":"a","change":{"actions":["delete"]}},
		{"address":"c","change":{"actions":["create","delete"]}},
		{"address":"d","change":{"actions":["update"]}},
		{"address":"e","change":{"actions":["no-op"]}},
		{"address":"f","change":{"actions":["read"]}}]}`))
	if err != nil || len(got) != 3 || got[0].Address != "a" || got[0].Replace || !got[1].Replace || !got[2].Replace {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := destructiveChanges([]byte("garbage")); err == nil {
		t.Error("garbage accepted")
	}
	if got, _ := destructiveChanges([]byte(`{}`)); len(got) != 0 {
		t.Error("an empty plan has no deletes")
	}
}

func TestStateListDistinguishesEmptyFromFailure(t *testing.T) {
	tf := &fakeTF{tl: &timeline{}}
	tf.stateOut = "a\n\n b \n"
	s, err := stateList(tf)
	if err != nil || !s["a"] || !s["b"] || len(s) != 2 {
		t.Fatalf("%v %v", s, err)
	}
	tf.stateErr = &tfFailure{Cmd: "state", Stderr: "Error: No valid credential sources found", Err: errors.New("exit status 1")}
	if s, err := stateList(tf); err == nil || s != nil {
		t.Error("an authentication failure must be an error")
	}
	tf.stateErr = errors.New("plain error")
	if _, err := stateList(tf); err == nil {
		t.Error("an unexplained failure must be an error")
	}
}

func TestVersionGuard(t *testing.T) {
	rc := func(n int) string { return fmt.Sprintf("0.0.0-rc.%d+abcdef0", n) }
	cases := []struct {
		recorded, current string
		allow, refused    bool
	}{
		{"", "1.0.0", false, false}, // never deployed
		{"1.2.3", "1.2.3", false, false},
		{"1.2.3", "1.2.4", false, false},
		{"1.2.3", "1.10.0", false, false}, // numeric, not lexical
		{"1.10.0", "1.9.9", false, true},
		{"2.0.0", "1.99.99", false, true},
		{"2.0.0", "1.0.0", true, false},
		{rc(7), rc(8), false, false},
		{rc(8), rc(7), false, true},
		{"1.2.3", rc(9), false, true}, // no order between a release and a candidate
		{rc(9), "1.2.3", false, true}, // ... in either direction
		{"1.2.3", "dev", false, true},
		{"dev", "1.2.3", false, true},
		{"dev", "dev", false, false},
		{"garbage", "1.2.3", false, true},
		{"garbage", "1.2.3", true, false},
	}
	for _, c := range cases {
		err := versionGuard(c.recorded, c.current, c.allow)
		if (err != nil) != c.refused {
			t.Errorf("versionGuard(%q, %q, allow=%v) = %v, refused should be %v", c.recorded, c.current, c.allow, err, c.refused)
		}
	}
}

func TestDeployDowngradeIsRefusedBeforeTerraform(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.env.rec.Bundle = "1.4.0"
	if !IsReported(h.run()) {
		t.Fatal("deployed an older release over a newer one")
	}
	if h.tl.count("terraform") != 0 || h.writes() != 0 {
		t.Errorf("went on:\n%s", h.tl)
	}
	h.mustContain("--allow-downgrade")
	h2 := newDeployHarness(t, 0)
	h2.env.rec.Bundle = "1.4.0"
	h2.env.flags.AllowDowngrade = true
	if err := h2.run(); err != nil {
		t.Fatalf("%v\n%s", err, h2.out.String())
	}
}

func TestDeployRefusesAStateThatIsNotThisInstalls(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.stateOut = "module.vpc.aws_vpc.this\n"
	h.tf.outputs = outputsJSON(0, func(v map[string]any) { v["cluster_name"] = "prod-eks" })
	h.tf.applied = true // the state already has outputs (they are the other cluster's)
	if !IsReported(h.run()) {
		t.Fatal("planned against someone else's state")
	}
	if h.tf.ran("plan") || h.tf.ran("apply") {
		t.Error("went on")
	}
	h.mustContain("does not belong to this install")
}

func TestDeployResumesAnUnfinishedFirstApply(t *testing.T) {
	// Resources in the state, no outputs yet: what an interrupted first apply leaves.
	h := newDeployHarness(t, 0)
	h.tf.stateOut = "module.vpc.aws_vpc.this\n"
	if err := h.run(); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	h.mustContain("unfinished earlier apply")
	// ... but not when the backend key does not name this cluster.
	h2 := newDeployHarness(t, 0)
	h2.tf.stateOut = "module.vpc.aws_vpc.this\n"
	h2.env.rec.Backend.Key = "darkplum/aws/someone-else/terraform.tfstate"
	if !IsReported(h2.run()) || h2.tf.ran("plan") {
		t.Fatal("resumed a state whose key names another cluster")
	}
	// ... nor when the key merely contains /<cluster>/ somewhere (the old substring test passed it).
	h3 := newDeployHarness(t, 0)
	h3.tf.stateOut = "module.vpc.aws_vpc.this\n"
	h3.env.rec.Backend.Key = "darkplum/aws/someone-else/" + h3.env.rec.ClusterName + "/terraform.tfstate"
	if !IsReported(h3.run()) || h3.tf.ran("plan") {
		t.Fatal("resumed a state whose key only contains the cluster name")
	}
	h3.mustContain("is not the one init derives")
}

// The resume trap: "Re-run darkplum deploy" must work when the previous run was
// interrupted while the cluster was still being created.
func TestDeployResumesWhileTheClusterIsStillBeingCreated(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.awsf.base.describeErr = nil
	h.awsf.base.status, h.awsf.base.noEndpoint = "CREATING", true
	h.tf.onApply = func() { h.awsf.base.status, h.awsf.base.noEndpoint = "ACTIVE", false }
	if err := h.run(); err != nil {
		t.Fatalf("a cluster that is CREATING stopped the resume:\n%v\n%s", err, h.out.String())
	}
	if !h.tf.ran("apply") {
		t.Error("terraform never got to finish the cluster")
	}
	h.mustContain("still being created")
}

func TestDeployStillStopsOnAWrongAccountClusterThatIsCreating(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.awsf.base.describeErr = nil
	h.awsf.base.status, h.awsf.base.noEndpoint = "CREATING", true
	h.awsf.base.arn = "arn:aws:eks:us-east-2:999999999999:cluster/dp-trial"
	h.awsf.base.caller = "999999999999"
	if !IsReported(h.run()) || h.tl.count("terraform") != 0 {
		t.Fatal("a cluster in another account must stop the run")
	}
}

// An ACTIVE cluster whose API cannot be reached is a network or access problem, not
// a creation in progress: stop before Terraform, with nothing changed.
func TestDeployStopsBeforeTerraformWhenAnActiveClustersAPIIsUnreachable(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.awsf.base.describeErr = nil
	h.k.handlers = append([]skHandler{{"get svc darkplum-web", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: Unable to connect to the server: dial tcp 10.0.0.1:443: i/o timeout")
	}}}, h.k.handlers...)
	if !IsReported(h.run()) {
		t.Fatal("went on past an unreachable ACTIVE cluster")
	}
	if h.tl.count("terraform") != 0 {
		t.Errorf("terraform ran:\n%s", h.tl)
	}
	if h.writes() != 0 {
		t.Errorf("Kubernetes was written to:\n%s", h.tl)
	}
	h.mustContain("not reachable", "Nothing was changed")
}

func TestDeployAuthorizationFailureAtPreflightIsStillAHardStop(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.awsf.base.describeErr = nil
	h.k.handlers = append([]skHandler{{"get svc darkplum-web", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: error: You must be logged in to the server (Unauthorized)")
	}}}, h.k.handlers...)
	if !IsReported(h.run()) || h.tl.count("terraform") != 0 {
		t.Fatal("an ACTIVE cluster that answers 401 must stop the run")
	}
}

func TestStrictSessionFailsWhereThePreflightOnlyWarns(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	unreadable := func(string) (time.Time, error) { return time.Time{}, errors.New("no export-credentials") }
	if r := sessionResult(unreadable, "acme", 30, now); r.status != checkWarn {
		t.Fatalf("the preflight is expected to warn: %+v", r)
	}
	if r := strictSessionWith(unreadable, "acme", 30, now); r.status != checkFail || !strings.Contains(r.hint, "--profile acme") {
		t.Errorf("a re-check that cannot read the expiry must fail: %+v", r)
	}
	soon := func(string) (time.Time, error) { return now.Add(10 * time.Minute), nil }
	if r := strictSessionWith(soon, "", 30, now); r.status != checkFail {
		t.Errorf("10 minutes left against a 30 minute bar: %+v", r)
	}
	long := func(string) (time.Time, error) { return now.Add(3 * time.Hour), nil }
	if r := strictSessionWith(long, "", 30, now); r.status != checkPass {
		t.Errorf("%+v", r)
	}
	if r := strictSessionWith(func(string) (time.Time, error) { return time.Time{}, nil }, "", 30, now); r.status != checkPass {
		t.Errorf("long-lived credentials never expire: %+v", r)
	}
}

func TestDeployCancelDuringTheGPUWaitIsNotADegradedDeploy(t *testing.T) {
	h := newDeployHarness(t, 1)
	h.gpuNode = func() bool { return false }
	ctx, cancel := context.WithCancel(context.Background())
	h.env.sleep = func(c context.Context, d time.Duration) error { cancel(); return c.Err() }
	h.passChecks()
	err := h.env.run(ctx)
	if _, ok := ExitCode(err); ok || !IsReported(err) {
		t.Fatalf("err = %v: an interrupt must not be reported as exit 3 (deployed, no GPU)", err)
	}
	h.mustContain("interrupted while waiting for a GPU")
	if strings.Contains(h.out.String(), "Darkplum is deployed") {
		t.Error("claimed to be deployed")
	}
}

func TestDeployNonGPUErrorInTheModelStepIsItsOwnFailure(t *testing.T) {
	h := newDeployHarness(t, 1)
	h.k.handlers = append([]skHandler{{"apply -f -", func(args []string, in []byte) ([]byte, error) {
		if strings.Contains(string(in), `"name":"vllm-inference"`) {
			return nil, errors.New(`kubectl: Error from server (Forbidden): deployments.apps is forbidden`)
		}
		return nil, nil
	}}}, h.k.handlers...)
	err := h.run()
	if code, ok := ExitCode(err); ok {
		t.Fatalf("a forbidden apply was reported as exit %d (no GPU)", code)
	}
	if !IsReported(err) {
		t.Fatalf("err = %v", err)
	}
	h.mustContain("not a GPU shortage", "Forbidden")
}

func TestDeployNoGPUPrintsWhatTheCLISees(t *testing.T) {
	h := newDeployHarness(t, 1)
	h.gpuNode = func() bool { return false }
	h.env.flags.GPUWait = time.Minute
	h.k.on("kube-system get pods", "nvidia-device-plugin-ds-x   0/1   Pending", nil)
	_ = h.run()
	if h.tl.first("name=nvidia-device-plugin-ds") < 0 {
		t.Error("the device plugin's pods were not looked at")
	}
	if h.tl.first("autoscaling describe-scaling-activities") < 0 && h.tl.first("autoscaling describe-auto-scaling-groups") < 0 {
		t.Error("the node groups' scaling activities were not looked at")
	}
	if strings.Contains(h.out.String(), "kubectl get nodes") {
		t.Error("told the operator to run kubectl instead of showing it")
	}
}

func TestDeployNodeWaitTimeoutShowsClusterAndScalingActivities(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"get nodes -o json", func([]string, []byte) ([]byte, error) { return []byte(h.nodesJSON("amd64", false)), nil }}}, h.k.handlers...)
	_ = h.run()
	if h.tl.first("cluster.status") < 0 || h.tl.first("autoscaling describe-auto-scaling-groups") < 0 {
		t.Errorf("no diagnostics gathered:\n%s", h.tl)
	}
	h.mustContain("node group scaling activities")
}

func TestDeployApplyFailureNamesTheResourceAndTheLastLines(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.streamText["apply"] = strings.Repeat("noise\n", 50) + "╷\n│ Error: creating EKS Cluster: LimitExceeded\n│\n│   with module.eks.module.eks.aws_eks_cluster.this[0],\n│   on main.tf line 1:\n╵"
	h.tf.streamErr["apply"] = errors.New("exit status 1")
	if !IsReported(h.run()) {
		t.Fatal("a failed apply passed")
	}
	h.mustContain("failing resource(s): module.eks.module.eks.aws_eks_cluster.this[0]", "last lines of terraform's output", "LimitExceeded")
	// The summary is the tail, not the whole scroll.
	if n := strings.Count(h.out.String(), "│ noise"); n > 30 {
		t.Errorf("%d noise lines in the summary", n)
	}
}

func TestDeployMirrorFailureShowsTheRegistryStatus(t *testing.T) {
	for code, want := range map[int]string{403: "ecr:PutImage", 404: "does not exist", 503: "having trouble"} {
		h := newDeployHarness(t, 0)
		h.mirrorErr = fmt.Errorf("api: cannot write: %w", &transport.Error{StatusCode: code})
		if !IsReported(h.run()) {
			t.Fatal("passed")
		}
		h.mustContain(fmt.Sprintf("HTTP %d", code), want)
	}
}

func TestDeployRolloutFailureShowsEventsAndStateOfThatDeploymentsPods(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"rollout status deployment/darkplum-api", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: error: timed out waiting for the condition")
	}}}, h.k.handlers...)
	h.k.on("get events", "0s Warning FailedMount pod/p-new", nil)
	h.k.on("describe pod p-new", "Name: p-new\nState: Waiting (ImagePullBackOff)", nil)
	if !IsReported(h.run()) {
		t.Fatal("passed")
	}
	if h.tl.first("involvedObject.name=p-new") < 0 || h.tl.first("describe pod p-new") < 0 {
		t.Errorf("the pod's own events and state were not gathered:\n%s", h.tl)
	}
	if h.tl.first("get events --field-selector type=Warning") >= 0 {
		t.Error("namespace-wide events are not scoped to the deployment")
	}
	h.mustContain("ImagePullBackOff", "FailedMount")
}

// During a roll, `logs deployment/x` picks one pod, usually the healthy old one, so the
// failing pod's own reason is what each pod's log must show. Measured on a live install:
// the old pod's health checks were printed and the database error never was.
func TestDeployRolloutFailureShowsTheLogOfEachPod(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"rollout status deployment/darkplum-api", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: error: timed out waiting for the condition")
	}}}, h.k.handlers...)
	h.k.on("logs p-new --tail=30 --all-containers --previous", "panic: previous run of the new pod", nil)
	h.k.on("logs p-new", "ping database: connection timed out", nil)
	h.k.on("logs p-old", "GET /health 200 from the old pod", nil)
	h.k.on("logs deployment/darkplum-api", "the one pod the deployment's log picked", nil)
	if !IsReported(h.run()) {
		t.Fatal("passed")
	}
	h.mustContain("log of p-new (previous container)", "panic: previous run of the new pod", "log of p-new", "ping database: connection timed out", "log of p-old", "from the old pod")
	if strings.Contains(h.out.String(), "the one pod the deployment's log picked") {
		t.Error("the deployment's log picks a pod, and here it hid the failing one")
	}
}

// With no pod list there are no names, so the deployment's log is all there is.
func TestDeployRolloutFailureFallsBackToTheDeploymentsLog(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{
		{"rollout status deployment/darkplum-api", func([]string, []byte) ([]byte, error) {
			return nil, errors.New("kubectl: error: timed out waiting for the condition")
		}},
		{"get pods -l app.kubernetes.io/name=darkplum-api -o json", func([]string, []byte) ([]byte, error) {
			return nil, errors.New("kubectl: error: cannot list")
		}},
	}, h.k.handlers...)
	h.k.on("logs deployment/darkplum-api", "the deployment's log", nil)
	if !IsReported(h.run()) {
		t.Fatal("passed")
	}
	h.mustContain("the deployment's log")
}

func TestSessionExpiredMatchesOnlySessionMessages(t *testing.T) {
	for _, m := range []string{"An error occurred (ExpiredToken) when calling", "The SSO session associated with this profile has expired",
		"Error loading SSO Token: Token for x does not exist", "The security token included in the request is expired", "RequestExpired: Request has expired"} {
		if !sessionExpired(m) && !strings.Contains(strings.ToLower(m), "sso token") {
			t.Errorf("%q not recognised", m)
		}
	}
	for _, m := range []string{"AccessDenied: not authorized to perform ecr:PutImage", "error: You must be logged in to the server (Unauthorized)",
		"Unable to locate credentials", "invalid credentials in the kubeconfig", "certificate has expired"} {
		if sessionExpired(m) {
			t.Errorf("%q is not an expired session; telling the operator to log in would hide the real problem", m)
		}
	}
}

func TestDeployPlanFileIsOwnerOnlySweptAndNoOpIsSaid(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.tf.planFile = true
	stale := filepath.Join(h.in.Dir(), "plan-20200101T000000Z.tfplan")
	staleD := filepath.Join(h.in.Dir(), "destroy-20200101T000000Z.tfplan")
	for _, f := range []string{stale, staleD} {
		if err := os.WriteFile(f, []byte("old secrets"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.tf.planMode != 0o600 {
		t.Errorf("the saved plan was mode %v when terraform read it, want 0600", h.tf.planMode)
	}
	// ... and it was already 0600 when terraform first wrote it: never briefly readable.
	if len(h.tf.planBefore) != 1 {
		t.Fatalf("plan paths seen: %v", h.tf.planBefore)
	}
	for p, mode := range h.tf.planBefore {
		if mode != 0o600 {
			t.Errorf("%s held mode %o (-1 = absent) when terraform wrote it, want 0600 pre-created", p, mode)
		}
	}
	for _, f := range []string{stale, staleD} {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s was not swept", f)
		}
	}

	h2 := newDeployHarness(t, 0)
	h2.tf.planJSON = `{"resource_changes":[{"address":"module.vpc.aws_vpc.this","change":{"actions":["no-op"]}}]}`
	h2.tf.applied = true // an install with nothing to change already has its outputs
	h2.awsf.base.describeErr = nil
	if err := h2.run(); err != nil {
		t.Fatal(err)
	}
	h2.mustContain("no infrastructure changes")
	if h2.tf.ran("apply") {
		t.Error("applied a plan with nothing in it")
	}
	if h2.tl.first("terraform output") < 0 {
		t.Error("the rest of the deploy must still run on a no-op plan")
	}
}

func TestDeployUnsignedImagesMustBeInTheInstallsRegistryAndAreReadWithItsLogin(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.unsigned = true
	h.unsignedHost = "registry.example.com"
	h.env.manifest.Channel = release.Dev
	h.env.flags.UnsignedImages = "x"
	if !IsReported(h.run()) {
		t.Fatal("mirrored an unsigned image from a stranger's registry")
	}
	if h.tl.count("mirror") != 0 || h.writes() != 0 {
		t.Errorf("went on:\n%s", h.tl)
	}
	h.mustContain("registry.example.com", "must already be in the install's registry")

	ok := newDeployHarness(t, 0)
	ok.unsigned = true
	ok.env.manifest.Channel = release.Dev
	ok.env.flags.UnsignedImages = "x"
	if err := ok.run(); err != nil {
		t.Fatalf("%v\n%s", err, ok.out.String())
	}
	if ok.env.srcAuth == nil {
		t.Error("the unsigned images' source was not read with the install's ECR login")
	}
	// A signed release reads its public source anonymously.
	signed := newDeployHarness(t, 0)
	if err := signed.run(); err != nil {
		t.Fatal(err)
	}
	if signed.env.srcAuth != nil {
		t.Error("a signed release's source was read with credentials")
	}
}

func TestDeployImageIDWithoutARegistryDigestWarnsInsteadOfFailing(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.imageID["darkplum-web"] = "sha256:" + strings.Repeat("e", 64) // a runtime that reports the config id
	if err := h.run(); err != nil {
		t.Fatalf("%v\n%s", err, h.out.String())
	}
	h.mustContain("carries no registry digest")
	// ... but a DIFFERENT digest is still a failure (covered by the per-service test).
}

func TestDeployStepNumbersOnlyGoUp(t *testing.T) {
	h := newDeployHarness(t, 1)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	prev := 0
	for _, m := range regexp.MustCompile(`(?m)^\[(\d+)/(\d+)\]`).FindAllStringSubmatch(h.out.String(), -1) {
		n, _ := strconv.Atoi(m[1])
		if m[2] != strconv.Itoa(deploySteps) || n <= prev {
			t.Errorf("step %s/%s after %d", m[1], m[2], prev)
		}
		prev = n
	}
	if prev != deploySteps {
		t.Errorf("last step %d of %d", prev, deploySteps)
	}
}

func TestDeploySessionRecheckedBeforeTheModelAndBeforeLayer1(t *testing.T) {
	for _, failAt := range []int{3, 4} { // mirror(1), platform(2), model(3), layer 1(4)
		h := newDeployHarness(t, 1)
		calls := 0
		h.env.sessionOK = func(int) checkResult {
			calls++
			if calls == failAt {
				return checkResult{name: "session lifetime", status: checkFail, detail: "unreadable"}
			}
			return checkResult{name: "session lifetime", status: checkPass}
		}
		if !IsReported(h.run()) {
			t.Fatalf("failAt=%d: passed", failAt)
		}
		if failAt == 3 && h.tl.first("nvidia") >= 0 {
			t.Error("the model step ran with a session about to lapse")
		}
		if failAt == 4 && h.tl.count("iam simulate") != 0 {
			t.Error("the self-test ran with a session about to lapse")
		}
	}
}

// An interrupt during a kube-side step ends the run there: nothing further is
// applied or waited for, and the interrupted wait is not diagnosed as a failure.
func TestDeployInterruptDuringARolloutStopsTheKubePhase(t *testing.T) {
	for _, during := range []string{"rollout status deployment/darkplum-api", "mirror"} {
		t.Run(during, func(t *testing.T) {
			h := newDeployHarness(t, 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if during == "mirror" {
				h.env.mirror = func(c context.Context, v verify.Verified, repos map[string]string, region string) ([]mirror.Mirrored, error) {
					cancel()
					return nil, c.Err()
				}
			} else {
				h.k.handlers = append([]skHandler{{during, func([]string, []byte) ([]byte, error) {
					cancel()
					return nil, errors.New("kubectl: interrupted: context canceled")
				}}}, h.k.handlers...)
			}
			h.passChecks()
			err := h.env.run(ctx)
			if !IsReported(err) {
				t.Fatalf("err = %v\n%s", err, h.out.String())
			}
			h.mustContain("interrupted", "re-run `darkplum deploy`")
			for _, later := range []string{"rollout status deployment/darkplum-gateway", "rollout status deployment/darkplum-web", "semantic-router", "iam simulate", "darkplum-install"} {
				if h.tl.count(later) != 0 {
					t.Errorf("%q ran after the interrupt:\n%s", later, h.tl)
				}
			}
			if during != "mirror" {
				// no diagnosis of the wait the interrupt cut short, no further kubectl at all
				evs := strings.Split(h.tl.String(), "\n")
				for _, e := range evs[h.tl.first(during)+1:] {
					if strings.HasPrefix(e, "kubectl") {
						t.Errorf("kubectl ran after the interrupt: %s", e)
					}
				}
			} else if h.tl.count("apply -f -") != 0 {
				t.Errorf("applied after an interrupted mirror:\n%s", h.tl)
			}
		})
	}
}

// gatewayEnv is VLLM_UPSTREAM as the applied gateway Deployment carries it.
func gatewayVLLMUpstream(t *testing.T, h *deployHarness) (string, bool) {
	t.Helper()
	for _, c := range h.k.matching("apply -f -") {
		var list struct {
			Items []manifests.Object `json:"items"`
		}
		if json.Unmarshal(c.stdin, &list) != nil {
			continue
		}
		for _, o := range list.Items {
			if o.Key() == "Deployment/darkplum-system/darkplum-gateway" {
				return manifests.EnvValue(o, "VLLM_UPSTREAM")
			}
		}
	}
	t.Fatal("the gateway was not applied")
	return "", false
}

func TestDeployBedrockOnlyWiresNoDefaultVLLM(t *testing.T) {
	h := newDeployHarness(t, 0)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if v, ok := gatewayVLLMUpstream(t, h); !ok || v != "" {
		t.Errorf("Bedrock-only gateway VLLM_UPSTREAM = %q (set=%v), want empty", v, ok)
	}
}

// gpu_desired_size = 0 after an earlier deploy that installed the model: the
// Service is still there, so the gateway keeps pointing at it.
func TestDeployKeepsTheDefaultVLLMWhileItsServiceExists(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"get svc vllm-inference", func([]string, []byte) ([]byte, error) { return []byte("service/vllm-inference"), nil }}}, h.k.handlers...)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if v, _ := gatewayVLLMUpstream(t, h); v != manifests.DefaultVLLMURL {
		t.Errorf("VLLM_UPSTREAM = %q, want %q", v, manifests.DefaultVLLMURL)
	}
}

func TestDeployUnreadableVLLMServiceIsNotTreatedAsAbsent(t *testing.T) {
	h := newDeployHarness(t, 0)
	h.k.handlers = append([]skHandler{{"get svc vllm-inference", func([]string, []byte) ([]byte, error) {
		return nil, errors.New("kubectl: Unable to connect to the server: i/o timeout")
	}}}, h.k.handlers...)
	if !IsReported(h.run()) {
		t.Fatal("applied the gateway without knowing whether the model runs")
	}
	if h.writes() != 0 {
		t.Errorf("wrote to the cluster:\n%s", h.tl)
	}
}

func TestLiveDefaultVLLMAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
		bad  bool
	}{
		"exists":       {nil, true, false},
		"no service":   {errors.New(`kubectl: Error from server (NotFound): services "vllm-inference" not found`), false, false},
		"no namespace": {errors.New(`kubectl: Error from server (NotFound): namespaces "darkplum-inference" not found`), false, false},
		"unreadable":   {errors.New("kubectl: Unable to connect to the server"), false, true},
	} {
		t.Run(name, func(t *testing.T) {
			k := newScriptKube(t).on("get svc vllm-inference", "", tc.err)
			got, err := liveDefaultVLLM(k.client(platformNS))
			if got != tc.want || (err != nil) != tc.bad {
				t.Errorf("got %v, %v", got, err)
			}
		})
	}
}
