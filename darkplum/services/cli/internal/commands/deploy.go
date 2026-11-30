package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	darkplum "github.com/scalecraft-dev/darkplum"
	"golang.org/x/term"

	"github.com/scalecraft-dev/darkplum/cli/internal/bundle"
	"github.com/scalecraft-dev/darkplum/cli/internal/iamcheck"
	"github.com/scalecraft-dev/darkplum/cli/internal/install"
	"github.com/scalecraft-dev/darkplum/cli/internal/kube"
	"github.com/scalecraft-dev/darkplum/cli/internal/manifests"
	"github.com/scalecraft-dev/darkplum/cli/internal/mirror"
	"github.com/scalecraft-dev/darkplum/cli/internal/release"
	"github.com/scalecraft-dev/darkplum/cli/internal/runner"
	"github.com/scalecraft-dev/darkplum/cli/internal/semrouter"
	"github.com/scalecraft-dev/darkplum/cli/internal/verify"
)

// DeployCmd is `darkplum deploy`: infrastructure, then the platform, in one
// command, and the upgrade path too. It is resumable by observation: every step
// looks at what is already there (Terraform's plan, the mirrored tags, the
// Secrets, the rollouts) and does only what is missing, so after any failure the
// answer is to run it again.
//
// The order is the point:
//
//	preflight (read-only) -> verify the release's signatures -> terraform
//	-> outputs -> cluster -> mirror -> network policies -> secrets -> api ->
//	gateway -> web -> install record -> GPU model -> Layer 1 self-test
//
// Nothing is written anywhere until the images verify, so a bad release costs
// seconds. Policies are applied before any workload starts.
type DeployCmd struct {
	MinSession     int  `name:"min-session" help:"Stop unless the AWS session outlasts this many minutes. Default: 90 with a self-hosted GPU model, 30 without." default:"0"`
	AllowDowngrade bool `name:"allow-downgrade" help:"Apply even though this darkplum is older than (or cannot be ordered against) the release that last applied the install."`
	ConfirmPlan    bool `name:"confirm-plan" help:"Approve a Terraform plan that deletes or replaces resources. Without it deploy shows the list and asks; it never approves a delete on its own, and there is no --yes that would."`

	ConvertRouterDefaults bool `name:"convert-router-defaults" help:"The semantic router is installed by helm with settings that differ from the ones Darkplum ships: take it over anyway, replacing them with the shipped decisions. Without it deploy stops and names the differences."`

	GPUWait time.Duration `name:"gpu-wait" hidden:"" help:"How long to wait for a GPU to become allocatable before reporting the platform healthy without it." default:"15m"`

	ReleaseImages  string `name:"release-images" hidden:"" help:"Development builds only: a release.json to deploy (its images are still verified)."`
	UnsignedImages string `name:"unsigned-images" hidden:"" help:"Development builds only: gateway=REPO@sha256:...,api=...,web=... Images are mirrored without any signature check and the install is marked image-trust: unsigned."`
}

// platformNS is where the platform's objects live; the manifests name it.
const platformNS = "darkplum-system"

const deploySteps = 14

// exitError is a command that did its work but wants a specific exit status.
type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }

// ExitCode reports an exit status a command asked for.
func ExitCode(err error) (int, bool) {
	var e exitError
	if errors.As(err, &e) {
		return e.code, true
	}
	return 0, false
}

// exitDegraded is the status of a deploy whose platform is healthy but whose
// self-hosted model has no GPU to run on.
const exitDegraded = 3

// Run executes `darkplum deploy`.
func (c *DeployCmd) Run(g *Globals) error {
	if g.Namespace != platformNS {
		return fmt.Errorf("deploy installs into %s; --namespace %q is not supported here", platformNS, g.Namespace)
	}
	in, rec, err := openInstall(g.Install)
	if err != nil {
		printCheckTo(os.Stdout, noInstallRow(err))
		return reportedError{"no install to deploy"}
	}
	m, err := release.Current()
	if err != nil {
		return err
	}
	tfv, err := readTFVars(in.TFVars())
	if err != nil {
		printCheckTo(os.Stdout, checkResult{name: "install settings", status: checkFail, detail: firstLine(err.Error()),
			hint: "run `darkplum init` to write them"})
		return reportedError{"no install settings"}
	}

	logf, logPath, err := openDeployLog(in, time.Now())
	if err != nil {
		return err
	}
	defer logf.Close()
	e := &deployEnv{
		out: newLockedWriter(io.MultiWriter(os.Stdout, logf)), logPath: logPath,
		in: in, rec: rec, tfv: tfv, manifest: m, flags: *c,
		now: time.Now, sleep: sleepCtx, heartbeat: 30 * time.Second, poll: 10 * time.Second,
		aws:         runWithStderr,
		interactive: term.IsTerminal(int(os.Stdin.Fd())),
		confirm: func(q string) bool {
			return strings.EqualFold(promptLine(q), "yes")
		},
	}
	e.useRealSeams()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	force, stop := watchInterrupts(e.out, cancel)
	defer stop()
	e.force = force
	return e.run(ctx)
}

func openDeployLog(in install.Install, now time.Time) (*os.File, string, error) {
	return openCommandLog(in, "deploy", now)
}

// openCommandLog creates <workspace>/logs/<command>-<time>.log (0600): the full
// output of one run, kept for support and for the next run's diagnosis.
func openCommandLog(in install.Install, command string, now time.Time) (*os.File, string, error) {
	if err := os.MkdirAll(in.LogsDir(), 0o700); err != nil {
		return nil, "", err
	}
	p := filepath.Join(in.LogsDir(), command+"-"+now.UTC().Format("20060102T150405Z")+".log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", err
	}
	return f, p, nil
}

// deployEnv is everything deploy touches, so tests replace the cloud, Terraform,
// the registry and the clock.
type deployEnv struct {
	out     io.Writer
	logPath string
	in      install.Install
	rec     install.Record
	tfv     tfvarsInfo
	// manifest is this binary's release manifest.
	manifest release.Manifest
	flags    DeployCmd

	now       func() time.Time
	startedAt time.Time // when the preflight passed; written to the clock after verification
	sleep     func(ctx context.Context, d time.Duration) error
	heartbeat time.Duration // how often apply reports it is still running
	poll      time.Duration // how often to look at a cluster that is changing

	// timing holds the run's clock for per-step and total elapsed time.
	timing stepClock

	// mutated is set when the run first changes anything, so a failure before then
	// can say nothing was touched.
	mutated bool
	// inspected is true once the existing cluster has been checked for conflicts
	// (or there was none to check).
	inspected bool
	// deferKube is true only while the preflight inspects the live cluster: the one
	// place a 401 may be postponed (see kubeRejected). deferredKube holds the refusal
	// that was postponed, until Terraform's state confirms or overturns it.
	deferKube    bool
	deferredKube *deferredKube
	// firstInstallInterrupted is interruptedFirstInstall's answer, taken at step 3.
	firstInstallInterrupted bool
	// srcAuth reads the image source when the images are unsigned (nil: anonymous).
	srcAuth authn.Authenticator
	ecrAuth func(region string) (authn.Authenticator, error)
	// force is closed by a second Ctrl-C and kills a running Terraform.
	force <-chan struct{}

	interactive bool
	confirm     func(question string) bool

	aws       cmdRunner
	checks    func(minSession int) []checkResult
	sessionOK func(minMinutes int) checkResult
	openTF    func() (tfRunner, string, error)
	cluster   func() (clusterTarget, checkResult, error)
	kube      func(t clusterTarget) *kube.Client
	resolve   func(ctx context.Context) (verify.Verified, error)
	platforms func(ctx context.Context, img release.Image) ([]string, error)
	mirror    func(ctx context.Context, v verify.Verified, repos map[string]string, region string) ([]mirror.Mirrored, error)
	iam       func(ctx context.Context, o iamcheck.Outputs) (iamcheck.Report, error)
}

// useRealSeams wires the production implementations of everything a test replaces.
func (e *deployEnv) useRealSeams() {
	e.checks = e.realChecks
	e.sessionOK = func(min int) checkResult { return strictSession(e.rec.Profile, min) }
	e.openTF = func() (tfRunner, string, error) { return openTF(e.in, e.rec) }
	e.cluster = func() (clusterTarget, checkResult, error) { return installCluster(e.in, e.aws) }
	e.kube = func(t clusterTarget) *kube.Client { return t.kube(platformNS) }
	e.resolve = e.realResolve
	e.ecrAuth = func(region string) (authn.Authenticator, error) {
		return mirror.ECRAuth(func(args ...string) (string, error) { return e.aws("aws", args...) }, e.rec.Profile, region)
	}
	e.platforms = func(ctx context.Context, img release.Image) ([]string, error) {
		return mirror.Platforms(ctx, img, mirror.Options{Source: e.srcOpts()})
	}
	e.mirror = func(ctx context.Context, v verify.Verified, repos map[string]string, region string) ([]mirror.Mirrored, error) {
		auth, err := e.ecrAuth(region)
		if err != nil {
			return nil, err
		}
		return mirror.Release(ctx, v, repos, auth, mirror.Options{Source: e.srcOpts()})
	}
	e.iam = func(ctx context.Context, o iamcheck.Outputs) (iamcheck.Report, error) {
		return iamcheck.Run(ctx, func(args ...string) (string, error) {
			return e.aws("aws", runner.ProfileArgs(e.rec.Profile, args...)...)
		}, o)
	}
}

// lockedWriter serialises writes: the apply heartbeat and Terraform's own output
// reach the same terminal and log from different goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func newLockedWriter(w io.Writer) *lockedWriter { return &lockedWriter{w: w} }

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (e *deployEnv) printf(format string, a ...any) { fmt.Fprintf(e.out, format, a...) }

func (e *deployEnv) step(n int, title string) {
	e.endStep()
	fmt.Fprintf(e.out, "\n%s\n", sHeader(fmt.Sprintf("[%d/%d] %s", n, deploySteps, title)))
	e.timing.now = e.now
	e.timing.stepStart, e.timing.stepOpen = e.timing.clock(), true
	if e.timing.start.IsZero() {
		e.timing.start = e.timing.stepStart
	}
}

// endStep says how long the step that is ending took.
func (e *deployEnv) endStep() {
	t := &e.timing
	if !t.stepOpen {
		return
	}
	t.stepOpen = false
	fmt.Fprintf(e.out, "  %s\n", sDim("step took "+elapsed(t.clock().Sub(t.stepStart))))
}

// finishTiming closes the last step and prints the total, once: on success just
// before the verdict, on any failure from the deferred call in run.
func (e *deployEnv) finishTiming() {
	if e.timing.done || e.timing.start.IsZero() {
		return
	}
	e.endStep()
	e.timing.done = true
	fmt.Fprintf(e.out, "\n%s\n", sDim("Total time: "+elapsed(e.timing.clock().Sub(e.timing.start))))
}

// noteDeployStart notes the moment the preflight passed. Nothing is written yet:
// a deploy refused at image verification (step 2) changes nothing, so it leaves no
// clock either. markDeployStart writes the note once verification has passed.
func (e *deployEnv) noteDeployStart() {
	e.timing.now = e.now
	e.startedAt = e.timing.clock().UTC()
}

// markDeployStart records, in the workspace, when this deploy began (the moment
// noteDeployStart took, so the time spent verifying still counts), once the
// preflight AND the image verification have passed: a refused deploy changed
// nothing and is not a deploy. A deploy that never finished keeps its earlier start.
func (e *deployEnv) markDeployStart() {
	c, ok := loadDeployClock(e.in)
	if ok && c.Finished.IsZero() {
		return
	}
	started := e.startedAt
	if started.IsZero() {
		started = e.timing.clock().UTC()
	}
	ever := c.EverFinished
	if ever.IsZero() {
		ever = c.Finished
	}
	if err := saveDeployClock(e.in, deployClock{Started: started, EverFinished: ever}); err != nil {
		e.printf("%s\n", sDim("(could not record the deploy start time: "+firstLine(err.Error())+")"))
	}
}

func (e *deployEnv) markDeployFinished() {
	c, ok := loadDeployClock(e.in)
	if !ok || !c.Finished.IsZero() {
		return
	}
	c.Finished = e.timing.clock().UTC()
	_ = saveDeployClock(e.in, c)
}

func (e *deployEnv) row(r checkResult) { printCheckTo(e.out, r) }

// stop prints a failed row and ends the run with the "already shown" error.
func (e *deployEnv) stop(r checkResult, msg string) error {
	e.row(r)
	return reportedError{msg}
}

func (e *deployEnv) minSession() int {
	if e.flags.MinSession > 0 {
		return e.flags.MinSession
	}
	if e.tfv.GPUDesired == 0 {
		return 30
	}
	return 90
}

// realChecks are the doctor's checks, run against the install's own profile and
// pinned account (the install record, not the ambient credentials).
func (e *deployEnv) realChecks(minSession int) []checkResult {
	p := e.rec.Profile
	checks := []checkResult{
		checkTool("terraform"), checkTool(runner.Kubectl), checkTool("aws"),
		checkAWSCreds(p), checkAWSSession(p, minSession), checkAccountMatch(p, e.rec.AccountIDs),
	}
	if acct := libraryAccount(e.rec); acct != "" {
		if r, bad := libraryNameCheck(e.rec.ClusterName, acct); bad {
			checks = append(checks, r)
		}
	}
	if e.tfv.GPUDesired > 0 {
		gpuType := defaultGPUInstance
		if e.tfv.GPUType != "" {
			gpuType = e.tfv.GPUType
		}
		checks = append(checks, checkAWSGPUQuota(e.rec.Region, p, gpuType))
		if len(e.tfv.AZs) > 0 {
			checks = append(checks, checkOfferings(newAWSCloud(p, e.aws), e.rec.Region, e.tfv.AZs, []string{defaultCPUInstance, gpuType}))
		}
	}
	return checks
}

func (e *deployEnv) run(ctx context.Context) (err error) {
	m := e.manifest
	e.printf("%s\n", sHeader("▸ deploy · "+e.rec.ClusterName+" · "+m.Version+" ("+m.Channel+")"))
	e.printf("%s\n", sDim("log: "+e.logPath))
	defer func() {
		if err != nil {
			e.finishTiming()
		}
		if _, exit := ExitCode(err); err != nil && !exit {
			if !e.mutated {
				e.printf("\n%s\n", sDim("Nothing was changed. Full log: "+e.logPath))
			} else {
				e.printf("\n%s\n", sDim("Re-run `darkplum deploy`: completed steps are skipped and it continues from where this stopped. Full log: "+e.logPath))
			}
		}
	}()

	// ---- 1. preflight: read-only ------------------------------------------------
	e.step(1, "Preflight (nothing is changed)")
	if r := e.devFlagsRefusal(); r != nil {
		return e.stop(*r, "dev-only flags refused")
	}
	failed := 0
	for _, r := range e.checks(e.minSession()) {
		e.row(r)
		if r.status == checkFail {
			failed++
		}
	}
	if failed > 0 {
		return reportedError{fmt.Sprintf("%d preflight check(s) failed; nothing was changed", failed)}
	}
	if err := versionGuard(e.rec.Bundle, e.manifest.Version, e.flags.AllowDowngrade); err != nil {
		return e.stop(checkResult{name: "release", status: checkFail, detail: firstLine(err.Error())}, "refusing to downgrade")
	}
	if err := e.inspectLive(); err != nil {
		return err
	}

	e.noteDeployStart()

	// ---- 2. verify the images before anything is written ------------------------
	e.step(2, "Verify the release's images")
	imgs, err := e.resolve(ctx)
	if err != nil {
		return err
	}
	e.markDeployStart()

	// ---- 3. terraform init and the audit log group ------------------------------
	e.step(3, "Terraform init")
	tf, note, err := e.openTF()
	if err != nil {
		return e.stop(checkResult{name: "terraform", status: checkFail, detail: firstLine(err.Error()),
			hint: "the shipped Terraform could not be prepared in the install's workspace"}, "cannot prepare terraform")
	}
	if note != "" {
		e.printf("%s\n", sWarn("! "+note))
	}
	if err := tf.Init(); err != nil {
		printTFDiagnostic(e.out, err)
		return e.stop(checkResult{name: "terraform init", status: checkFail, detail: firstLine(err.Error()),
			hint: e.loginHint(tfErrorText(err))}, "terraform init failed")
	}
	state, err := stateList(tf)
	if err != nil {
		printTFDiagnostic(e.out, err)
		return e.stop(checkResult{name: "terraform state", status: checkFail, detail: firstLine(err.Error()),
			hint: e.loginHint(tfErrorText(err)) + ". Nothing was applied"}, "cannot read the state")
	}
	warn, err := checkStateOwnership(tf, e.rec, state, false)
	if err != nil {
		printTFDiagnostic(e.out, err)
		return e.stop(checkResult{name: "terraform state", status: checkFail, detail: firstLine(err.Error()),
			hint: "check backend.hcl; nothing was applied"}, "the state is not this install's")
	}
	if warn != "" {
		e.row(checkResult{name: "terraform state", status: checkWarn, detail: warn})
	}
	if err := e.settleInterruptedInstall(ctx, tf, state); err != nil {
		return err
	}
	adopt, err := e.adoptLogGroup(state)
	if err != nil {
		return e.stop(checkResult{name: "audit log group", status: checkFail, detail: firstLine(err.Error()),
			hint: "nothing was applied; fix the above and re-run"}, "cannot check the audit log group")
	}

	adoptLib, err := e.libraryBucketStep(tf, state)
	if err != nil {
		if IsReported(err) {
			return err
		}
		return e.stop(checkResult{name: "library bucket", status: checkFail, detail: firstLine(err.Error()),
			hint: "nothing was applied; fix the above and re-run"}, "cannot check the library bucket")
	}

	// ---- 4. plan, confirm, apply ------------------------------------------------
	e.step(4, "Terraform plan and apply")
	if err := e.planAndApply(ctx, tf, adopt, adoptLib); err != nil {
		return err
	}

	// ---- 5. outputs, read once, after apply --------------------------------------
	e.step(5, "Read the infrastructure's outputs")
	raw, err := tf.Capture("output", "-json")
	if err != nil {
		printTFDiagnostic(e.out, err)
		return e.stop(checkResult{name: "terraform output", status: checkFail, detail: firstLine(err.Error())}, "cannot read the outputs")
	}
	out, err := parseOutputs(raw)
	if err != nil {
		return e.stop(checkResult{name: "terraform output", status: checkFail, detail: firstLine(err.Error()),
			hint: "the apply finished but its outputs are incomplete; this is a bug in the shipped Terraform, not something to patch around"}, "incomplete outputs")
	}
	if out.ClusterName != e.rec.ClusterName || out.Region != e.rec.Region {
		return e.stop(checkResult{name: "terraform output", status: checkFail,
			detail: fmt.Sprintf("the state describes cluster %s in %s, the install is %s in %s", out.ClusterName, out.Region, e.rec.ClusterName, e.rec.Region),
			hint:   "the state backend does not belong to this install; check backend.hcl"}, "state and install disagree")
	}
	e.row(checkResult{name: "outputs", status: checkPass, detail: fmt.Sprintf("cluster %s · %d GPU node(s)", out.ClusterName, out.GPUDesired)})
	switch {
	case out.LibraryStoreURL != "":
		e.row(checkResult{name: "library store", status: checkPass, detail: out.LibraryStoreURL})
	case out.LibraryBucketEnabled != nil && !*out.LibraryBucketEnabled:
		// The default: the Library lives in the install's Postgres and the api's
		// LIBRARY_STORE_URL stays empty.
		e.row(checkResult{name: "library store", status: checkPass, detail: "Postgres (no bucket; library_bucket_enabled = true in terraform.tfvars adds one)"})
	default:
		e.row(checkResult{name: "library store", status: checkWarn, detail: "terraform printed no library_store_url output: the Library stays in Postgres only",
			hint: "the outputs are written by the Terraform step; run `darkplum deploy` again if the apply was skipped or stopped"})
	}
	if imgs.Unsigned() {
		if err := e.unsignedSources(imgs, out); err != nil {
			return err
		}
	}

	// ---- 6. cluster ----------------------------------------------------------------
	e.step(6, "Connect to the cluster")
	t, row, err := e.cluster()
	if err != nil {
		return e.stop(row, "cannot reach the cluster")
	}
	e.row(row)
	// Every kubectl call from here observes the interrupt: none starts once it is
	// cancelled, and a running one (a rollout wait) is stopped, not waited out.
	kc := e.kube(t).WithContext(ctx)
	if !e.inspected {
		// The cluster could not be read at preflight (it was still being created,
		// unreachable, or rejecting this identity before its access entry existed). It
		// is up now; nothing has been applied to it yet. A 401 is first given the short
		// window EKS needs to honour an access entry made a moment ago.
		e.waitForKubeAccess(ctx, func() error {
			_, err := kc.Run(nil, "-n", platformNS, "get", "svc", "darkplum-web", "-o", "json")
			return err
		})
		if reachable, err := e.checkConflicts(kc); err != nil {
			return err
		} else if !reachable {
			return e.stop(checkResult{name: "cluster", status: checkFail, detail: "the cluster's API is not reachable from here",
				hint: "nothing was applied to Kubernetes; check your network (the API endpoint) and re-run"}, "cluster unreachable")
		}
	}
	nodes, err := e.waitNodes(ctx, kc)
	if err != nil {
		e.nodeDiagnostics(kc)
		return e.stop(checkResult{name: "nodes", status: checkFail, detail: firstLine(err.Error()),
			hint: "no node became Ready; the cluster's status and the node groups' scaling activities are above (an instance quota or capacity problem shows there). Fix it and re-run"}, "no Ready node")
	}
	e.row(checkResult{name: "nodes", status: checkPass, detail: fmt.Sprintf("%d Ready (%s)", len(nodes), strings.Join(archSet(nodes), ", "))})
	if err := e.checkArch(ctx, imgs, nodes); err != nil {
		return err
	}

	// ---- 7. mirror -------------------------------------------------------------------
	e.step(7, "Copy the verified images into your registry")
	if r := e.sessionOK(20); r.status == checkFail {
		return e.stop(r, "the AWS session is about to expire")
	}
	if err := e.checkInterrupt(ctx); err != nil {
		return err
	}
	mirrored, err := e.mirror(ctx, imgs, out.Repos, out.Region)
	if err != nil {
		if ierr := e.checkInterrupt(ctx); ierr != nil {
			return ierr
		}
		detail, hint := firstLine(err.Error()), e.loginHint(err.Error())
		var te *transport.Error
		if errors.As(err, &te) {
			detail = fmt.Sprintf("the registry answered HTTP %d: %s", te.StatusCode, detail)
			switch te.StatusCode {
			case 401, 403:
				hint = "the registry refused the request: your AWS identity needs ecr:BatchCheckLayerAvailability, ecr:InitiateLayerUpload, ecr:UploadLayerPart, ecr:CompleteLayerUpload and ecr:PutImage on the install's repositories (or the login lapsed: " + e.loginHint("ExpiredToken") + ")"
			case 404:
				hint = "a repository does not exist: the infrastructure may have been destroyed or not applied; run `darkplum deploy` again"
			case 429, 500, 502, 503, 504:
				hint = "the registry is having trouble; wait a minute and re-run"
			}
		}
		return e.stop(checkResult{name: "mirror", status: checkFail, detail: detail,
			hint: hint + " (copies already made are kept)"}, "cannot mirror the images")
	}
	images := map[string]string{}
	for _, mi := range mirrored {
		images[mi.Service] = mi.Ref
		d := "already there"
		if mi.Copied {
			d = "copied"
		}
		e.row(checkResult{name: mi.Service, status: checkPass, detail: mi.Ref + " · " + d})
	}

	// ---- 8-10. platform ----------------------------------------------------------------
	if r := e.sessionOK(10); r.status == checkFail {
		return e.stop(r, "the AWS session is about to expire")
	}
	fsys, err := tf.K8s()
	if err != nil {
		return e.stop(checkResult{name: "manifests", status: checkFail, detail: firstLine(err.Error())}, "cannot read the bundle")
	}
	upstreams, err := carriedUpstreams(kc)
	if err != nil {
		return e.stop(checkResult{name: "gateway models", status: checkFail, detail: firstLine(err.Error()),
			hint: "the live gateway's model list could not be read; applying without it would drop the models added with `darkplum models add`"}, "cannot read the live gateway")
	}
	defaultVLLM := out.GPUDesired > 0
	if !defaultVLLM {
		// Not asking for the self-hosted model now, but an earlier deploy may have
		// installed it: the gateway keeps pointing at it until it is removed.
		if defaultVLLM, err = liveDefaultVLLM(kc); err != nil {
			return e.stop(checkResult{name: "self-hosted model", status: checkFail, detail: firstLine(err.Error()),
				hint: "the live vllm-inference Service could not be read; applying without it could cut the gateway off from a model that is running"}, "cannot read the live cluster")
		}
	}
	phases, err := manifests.Platform(fsys, manifests.Inputs{
		Images: images, BedrockRegion: out.InferenceRegion, BedrockModelFilter: out.BedrockModelFilter,
		VLLMUpstreams: upstreams, DefaultVLLM: defaultVLLM, ServiceCIDR: out.ServiceCIDR, VPCCIDR: out.VPCCIDR,
		LibraryStoreURL: out.LibraryStoreURL, LibraryRegion: out.Region,
	})
	if err != nil {
		return e.stop(checkResult{name: "manifests", status: checkFail, detail: firstLine(err.Error())}, "the platform manifests do not render")
	}
	if err := e.applyPlatform(ctx, kc, phases, out, images); err != nil {
		return err
	}

	// ---- 11. install record ------------------------------------------------------------
	e.step(12, "Record the install")
	if err := e.recordInstall(kc, imgs, images); err != nil {
		return e.stop(checkResult{name: "darkplum-install", status: checkFail, detail: firstAndLastLine(err.Error())}, "cannot write the install record")
	}
	e.row(checkResult{name: "darkplum-install", status: checkPass, detail: m.Version + " · image-trust " + trustWord(imgs)})

	// ---- 13. semantic router (the install's setting: applied or removed) ----------------
	e.step(13, "Semantic router")
	if err := e.checkInterrupt(ctx); err != nil {
		return err
	}
	if err := e.routerStep(ctx, kc, fsys); err != nil {
		return err
	}

	// ---- 14. GPU model (never blocks the platform) and the Layer 1 self-test --------------
	e.step(14, "Self-hosted model and the Layer 1 self-test")
	degraded := false
	if out.GPUDesired == 0 {
		e.row(checkResult{name: "self-hosted model", status: checkPass, detail: "gpu_desired_size = 0: Bedrock models only (raise it in `darkplum init`, then deploy)"})
	} else {
		if r := e.sessionOK(15); r.status == checkFail {
			return e.stop(r, "the AWS session is about to expire; the platform is deployed, run `darkplum deploy` again to finish")
		}
		if err := e.deployGPU(ctx, kc, fsys, out); err != nil {
			var ng *noGPUError
			switch {
			case ctx.Err() != nil:
				// An interrupt is not "deployed with a warning".
				return e.stop(checkResult{name: "self-hosted model", status: checkFail, detail: "interrupted while waiting for a GPU",
					hint: "the platform is deployed; run `darkplum deploy` again to finish the model"}, "interrupted")
			case errors.As(err, &ng):
				degraded = true
				e.row(checkResult{name: "self-hosted model", status: checkWarn, detail: firstLine(err.Error()),
					hint: "the platform is healthy and Bedrock models work; fix the GPU and run `darkplum deploy` again"})
				e.gpuDiagnostics(kc)
			default:
				return e.stop(checkResult{name: "self-hosted model", status: checkFail, detail: "could not be deployed: " + firstLine(err.Error()),
					hint: "this is not a GPU shortage; the platform is healthy and Bedrock models work. Fix the error and run `darkplum deploy` again"}, "the self-hosted model could not be deployed")
			}
		}
	}
	if r := e.sessionOK(5); r.status == checkFail {
		return e.stop(r, "the AWS session expired before the Layer 1 self-test; run `darkplum deploy` again")
	}
	iamFailed := e.layer1(ctx, out)
	if iamFailed {
		return reportedError{"the gateway role does not behave as configured"}
	}

	e.markDeployFinished()
	e.finishTiming()
	e.printf("\n%s\n", sSuccess("✓ Darkplum is deployed."))
	if degraded {
		e.printf("%s\n", sWarn("! Degraded: the platform is healthy, the self-hosted model is not running (no GPU). Exit status 3."))
		e.printf("\nNext: darkplum configure\n")
		return exitError{exitDegraded, "platform healthy, no GPU for the self-hosted model"}
	}
	if out.GPUDesired > 0 {
		e.printf("%s\n", sDim("The self-hosted model is loading (15-25 minutes); configure shows its progress."))
	} else {
		e.printf("%s\n", sDim("Bedrock-only install. Add self-hosted models later: `darkplum init` (Self-hosted GPU), then `darkplum deploy`."))
	}
	e.printf("\nNext: darkplum configure\n")
	return nil
}

// routerStep makes the cluster match the install's semantic router setting.
//
// On: DetectHelm, CheckTakeover (the proof Apply demands), Apply (objects, wait
// until the router is ready, point the gateway at it), and only then
// FinishTakeover, which deletes helm's release records so a later `helm upgrade`
// cannot fight the CLI. A failure before that leaves the helm records in place.
// Off: remove what Darkplum applied (selected by its label), and nothing else.
func (e *deployEnv) routerStep(ctx context.Context, kc *kube.Client, fsys fs.FS) error {
	if !e.rec.SemanticRouter {
		return e.routerOff(ctx, kc, fsys)
	}
	if r := e.sessionOK(35); r.status == checkFail {
		return e.stop(r, "the AWS session is about to expire; the router can take up to 30 minutes to become ready")
	}
	objs, err := semrouter.Objects(fsys, platformNS)
	if err != nil {
		return e.stop(checkResult{name: "semantic router", status: checkFail, detail: firstLine(err.Error()),
			hint: "this build cannot install the router; use a release build, or turn it off in `darkplum init`"}, "this build has no semantic router")
	}
	rel, err := semrouter.DetectHelm(kc)
	if err != nil {
		return e.stop(checkResult{name: "semantic router", status: checkFail, detail: firstLine(err.Error()),
			hint: "cannot tell whether a helm-installed router exists; the router was not touched"}, "cannot inspect helm releases")
	}
	tok, err := e.takeover(rel)
	if err != nil {
		return err
	}
	if tok.Found() {
		e.row(checkResult{name: "semantic router", status: checkPass, detail: "taking over the helm release; its workload keeps running"})
	}
	if err := e.checkInterrupt(ctx); err != nil {
		return err
	}
	if err := semrouter.Apply(kc, tok, objs, e.out); err != nil {
		if ierr := e.checkInterrupt(ctx); ierr != nil {
			return ierr
		}
		return e.stop(checkResult{name: "semantic router", status: checkFail, detail: err.Error(),
			hint: "the platform is deployed; re-run `darkplum deploy` (idempotent) or turn the router off in `darkplum init`"}, "the semantic router did not become ready")
	}
	if tok.Found() {
		if err := semrouter.FinishTakeover(kc, tok); err != nil {
			return e.stop(checkResult{name: "semantic router", status: checkFail, detail: err.Error(),
				hint: "the router runs; re-run `darkplum deploy` to finish removing helm's release records"}, "cannot finish taking over the helm release")
		}
	}
	e.row(checkResult{name: "semantic router", status: checkPass, detail: "on · " + semrouter.URL(platformNS)})
	return nil
}

// routerOff removes the router Darkplum applied, when there is one. It never
// touches a helm-installed router (no Darkplum label), nor the gateway's setting
// that points at it.
func (e *deployEnv) routerOff(ctx context.Context, kc *kube.Client, fsys fs.FS) error {
	out, err := kc.NS(nil, "get", "deploy", "-l", semrouter.ComponentLabel+"="+semrouter.Component, "-o", "name")
	if err != nil {
		return e.stop(checkResult{name: "semantic router", status: checkFail, detail: firstLine(err.Error()),
			hint: "cannot tell whether the router is installed"}, "cannot inspect the semantic router")
	}
	if strings.TrimSpace(out) == "" {
		e.row(checkResult{name: "semantic router", status: checkPass, detail: "off"})
		return nil
	}
	objs, _ := semrouter.Objects(fsys, platformNS) // kinds only; the label selects what is removed
	if err := semrouter.Remove(kc, objs, e.out); err != nil {
		if ierr := e.checkInterrupt(ctx); ierr != nil {
			return ierr
		}
		return e.stop(checkResult{name: "semantic router", status: checkFail, detail: err.Error(),
			hint: "re-run `darkplum deploy`"}, "cannot remove the semantic router")
	}
	e.row(checkResult{name: "semantic router", status: checkPass, detail: "off · removed; routed aliases fall back to their default route"})
	return nil
}

// checkInterrupt ends the run, without a diagnosis of whatever the interrupt
// cut short, when the context is done.
func (e *deployEnv) checkInterrupt(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return e.stop(checkResult{name: "interrupted", status: checkFail, detail: "stopped at your request",
		hint: "completed steps are kept; re-run `darkplum deploy` to continue"}, "interrupted")
}

// loginHint is the remedy for an expired session when the failure looks like one.
func (e *deployEnv) loginHint(msg string) string {
	if !sessionExpired(msg) {
		return "fix the above and re-run"
	}
	login := "aws sso login"
	if e.rec.Profile != "" {
		login += " --profile " + e.rec.Profile
	}
	return "your AWS session expired: run `" + login + "`, then re-run"
}

// sessionExpired recognises the messages AWS and its tools give for an expired or
// lapsed session, and only those: "credentials" or "unauthorized" in a message
// also describe a missing permission, where logging in again changes nothing.
func sessionExpired(msg string) bool {
	l := strings.ToLower(msg)
	for _, s := range []string{"expiredtoken", "requestexpired", "the sso session", "sso token", "token included in the request is expired",
		"security token included in the request is expired", "token has expired", "refresh token has expired"} {
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}

func trustWord(v verify.Verified) string {
	if v.Unsigned() {
		return "unsigned"
	}
	return "verified"
}

// ---- dev-only flags ---------------------------------------------------------

// devFlagsRefusal enforces that --release-images and --unsigned-images exist only
// on development builds, and that a development build says which images it means.
func (e *deployEnv) devFlagsRefusal() *checkResult {
	f := e.flags
	dev := f.ReleaseImages != "" || f.UnsignedImages != ""
	switch e.manifest.Channel {
	case release.Dev:
		switch {
		case f.ReleaseImages != "" && f.UnsignedImages != "":
			return &checkResult{name: "images", status: checkFail, detail: "--release-images and --unsigned-images are exclusive"}
		case !dev:
			return &checkResult{name: "images", status: checkFail, detail: "this is a development build: it carries no images",
				hint: "use a release binary, or pass --release-images <release.json> / --unsigned-images gateway=REF,api=REF,web=REF"}
		}
	default:
		if dev {
			return &checkResult{name: "images", status: checkFail,
				detail: "--release-images and --unsigned-images are for development builds; this is a " + e.manifest.Channel + " build",
				hint:   "a release binary deploys exactly the images it was built with, after verifying their signatures"}
		}
	}
	return nil
}

var unsignedRefRe = regexp.MustCompile(`^([^\s@=,]+)@(sha256:[0-9a-f]{64})$`)

// realResolve decides which images are deployed and proves what can be proved
// about them: a release or release candidate's three images are verified against
// the signing identity in its manifest, each under its own run; a development
// build's hand-given images are marked unsigned.
func (e *deployEnv) realResolve(ctx context.Context) (verify.Verified, error) {
	m := e.manifest
	f := e.flags
	if m.Channel == release.Dev {
		if f.UnsignedImages != "" {
			dm := release.Manifest{Schema: 1, Channel: release.Dev, Version: "dev", Images: map[string]release.Image{}}
			for _, kv := range strings.Split(f.UnsignedImages, ",") {
				svc, ref, ok := strings.Cut(kv, "=")
				sub := unsignedRefRe.FindStringSubmatch(ref)
				if !ok || sub == nil || !isService(svc) {
					return verify.Verified{}, e.stop(checkResult{name: "images", status: checkFail, detail: fmt.Sprintf("--unsigned-images entry %q", kv),
						hint: "each is service=repository@sha256:<64 hex>, for gateway, api and web"}, "bad --unsigned-images")
				}
				dm.Images[svc] = release.Image{Repository: sub[1], Digest: sub[2], RunAttempt: "1"}
			}
			if len(dm.Images) != len(release.Services) {
				return verify.Verified{}, e.stop(checkResult{name: "images", status: checkFail, detail: "--unsigned-images needs gateway, api and web"}, "bad --unsigned-images")
			}
			v, err := verify.Unverified(dm)
			if err != nil {
				return verify.Verified{}, err
			}
			e.row(checkResult{name: "images", status: checkWarn, detail: "UNSIGNED: development build, nothing was verified",
				hint: "the install is marked image-trust: unsigned"})
			return v, nil
		}
		raw, err := os.ReadFile(f.ReleaseImages)
		if err != nil {
			return verify.Verified{}, e.stop(checkResult{name: "images", status: checkFail, detail: firstLine(err.Error())}, "cannot read --release-images")
		}
		if m, err = release.Parse(raw); err != nil {
			return verify.Verified{}, e.stop(checkResult{name: "images", status: checkFail, detail: firstLine(err.Error())}, "bad --release-images")
		}
	}
	dir, err := verify.DefaultCacheDir()
	if err != nil {
		return verify.Verified{}, err
	}
	v, err := verify.NewLive(dir)
	if err != nil {
		return verify.Verified{}, e.stop(checkResult{name: "trust root", status: checkFail, detail: firstLine(err.Error()),
			hint: "needs https://tuf-repo-cdn.sigstore.dev; check the network and retry"}, "cannot establish the sigstore trust root")
	}
	vr, err := v.VerifyRelease(ctx, verify.RegistryFetcher(), m)
	bad := 0
	for _, svc := range release.Services {
		if res, ok := vr.Results[svc]; ok {
			e.row(checkResult{name: svc, status: checkPass, detail: m.Images[svc].Ref() + " · " + res.RunInvocationURI})
			continue
		}
		bad++
		e.row(checkResult{name: svc, status: checkFail, detail: m.Images[svc].Ref(),
			hint: "no signature from the release workflow's identity; do not deploy this image"})
	}
	if err != nil || bad > 0 {
		if err != nil {
			e.printf("%s\n", sDim(err.Error()))
		}
		return verify.Verified{}, reportedError{fmt.Sprintf("%d of %d images failed verification; nothing was changed", bad, len(release.Services))}
	}
	return vr, nil
}

func isService(s string) bool {
	for _, x := range release.Services {
		if x == s {
			return true
		}
	}
	return false
}

// ---- live cluster inspection ------------------------------------------------------

const lbSchemeAnnotation = "service.beta.kubernetes.io/aws-load-balancer-scheme"

// inspectLive looks at an existing install's cluster before anything is changed.
// A cluster that does not exist yet is a first install. A cluster that exists
// but cannot be validated (another account's credentials, no access) stops the
// run: deploy does not guess what is running.
//
// Two states it will not deploy over, because the new release would silently
// change them:
//   - an internet-facing (or any LoadBalancer) darkplum-web Service, left by the
//     old expose-web: the shipped Service is cluster-internal and the team's
//     address is a private load balancer, so applying it would take the public
//     address down without warning;
//   - a semantic router installed by helm, which this release does not manage.
//
// An ACTIVE cluster whose API cannot be reached also stops the run here. Only a
// cluster still being created (ErrClusterNotReady) is carried past this point.
func (e *deployEnv) inspectLive() error {
	e.deferKube = true
	defer func() { e.deferKube = false }()
	t, row, err := e.cluster()
	switch {
	case errors.Is(err, errClusterNotFound):
		e.row(checkResult{name: "cluster", status: checkPass, detail: "none yet: a first install"})
		e.inspected = true
		return nil
	case errors.Is(err, errClusterNotReady):
		// An interrupted first deploy leaves exactly this. It must be resumable: stopping
		// here would make "re-run darkplum deploy" a lie. The checks below are repeated
		// once the cluster is up, before anything is applied to it.
		e.row(checkResult{name: "cluster", status: checkWarn, detail: row.detail,
			hint: "still being created (an earlier deploy was interrupted); continuing so Terraform can finish it"})
		return nil
	case err != nil:
		return e.stop(row, "cannot inspect the existing cluster; nothing was changed")
	}
	e.row(row)
	reachable, err := e.checkConflicts(e.kube(t))
	if errors.Is(err, errKubeDeferred) {
		// The cluster rejects this identity because the apply never made its access
		// entry (see kubeRejected). Left uninspected: step 6 reads it once it is up.
		return nil
	}
	if err != nil {
		return err
	}
	if !reachable {
		// The cluster is ACTIVE (it validated), so an unreachable API is a network or
		// access problem, not a creation in progress. Stop before Terraform: nothing
		// has been changed, and the exposure and router checks have not run.
		return e.stop(checkResult{name: "cluster", status: checkFail, detail: "the cluster is ACTIVE but its API is not reachable from here",
			hint: "check your network and that the cluster's API endpoint is reachable from this machine, then re-run. Nothing was changed"}, "cluster API unreachable")
	}
	e.inspected = true
	return nil
}

// checkConflicts is the part of the inspection that needs the cluster's API.
// reachable is false (with no error) when it cannot be reached, so the caller can
// try again later; anything else that stops it is an error.
func (e *deployEnv) checkConflicts(kc *kube.Client) (reachable bool, err error) {
	svc, err := kc.Run(nil, "-n", platformNS, "get", "svc", "darkplum-web", "-o", "json")
	switch {
	case err == nil:
		if ex := webExposure(svc); ex != "" {
			return true, e.stop(checkResult{name: "web exposure", status: checkFail, detail: ex,
				hint: "this release serves the web UI on a private load balancer and keeps the darkplum-web Service cluster-internal. " +
					"Deploying would remove the address above without warning. " + e.unchanged() + ". To move to private: " +
					"`eval \"$(darkplum kubeconfig)\"`, then `kubectl -n darkplum-system patch svc darkplum-web --type=merge -p '{\"spec\":{\"type\":\"ClusterIP\"}}'` " +
					"and re-run deploy. To keep the public address, stay on the release that created it."}, "internet-facing web service")
		}
	case kubeNotFound(err, "services", "darkplum-web"), kubeNoNamespace(err, platformNS):
	case unreachable(err):
		return false, nil
	case kubeUnauthorized(err):
		return true, e.kubeRejected(e.unauthorizedRow("web exposure", err), "cannot inspect the web service")
	default:
		return true, e.stop(checkResult{name: "web exposure", status: checkFail, detail: firstLine(err.Error()),
			hint: "cannot tell how the web UI is exposed; " + strings.ToLower(e.unchanged())}, "cannot inspect the web service")
	}

	// The local record knows what this machine applied; the cluster knows what anyone did.
	switch cv, err := clusterVersion(kc); {
	case err == nil:
		if err := versionGuardCluster(cv, e.manifest.Version, e.flags.AllowDowngrade); err != nil {
			return true, e.stop(checkResult{name: "release", status: checkFail, detail: firstLine(err.Error())}, "refusing to downgrade")
		}
	case unreachable(err):
		return false, nil
	case kubeUnauthorized(err):
		return true, e.kubeRejected(e.unauthorizedRow("release", err), "cannot read the cluster's release record")
	default:
		e.row(checkResult{name: "release", status: checkWarn, detail: "the cluster's own release record could not be read: " + firstLine(err.Error()),
			hint: "continuing on the local record only"})
	}
	return e.checkRouterTakeover(kc)
}

// checkRouterTakeover looks for a semantic router that helm installed (read only,
// no helm binary). With the router on in the install's settings, a helm router
// with the shipped values is taken over later (step 13) and one with other values
// is refused here, before anything is changed, unless --convert-router-defaults
// says the operator accepts losing them. With the router off the release is not
// touched at all: it is not Darkplum's.
func (e *deployEnv) checkRouterTakeover(kc *kube.Client) (reachable bool, err error) {
	rel, err := semrouter.DetectHelm(kc)
	if err != nil {
		if unreachable(err) {
			return false, nil
		}
		if kubeUnauthorized(err) {
			return true, e.kubeRejected(e.unauthorizedRow("semantic router", err), "cannot inspect helm releases")
		}
		return true, e.stop(checkResult{name: "semantic router", status: checkFail, detail: firstLine(err.Error()),
			hint: "cannot tell whether a helm-installed router exists; " + strings.ToLower(e.unchanged())}, "cannot inspect helm releases")
	}
	if !rel.Found {
		return true, nil
	}
	if !e.rec.SemanticRouter {
		e.row(checkResult{name: "semantic router", status: checkWarn, detail: "installed by helm (release semantic-router); this install's router setting is off",
			hint: "deploy leaves it alone. To let Darkplum manage it: `darkplum init`, turn the semantic router on, then deploy"})
		return true, nil
	}
	if _, err := e.takeover(rel); err != nil {
		return true, err
	}
	return true, nil
}

// takeover decides whether the helm release can be taken over, and says so.
func (e *deployEnv) takeover(rel semrouter.HelmRelease) (semrouter.Takeover, error) {
	k8s, err := embeddedK8s()
	if err != nil {
		return semrouter.Takeover{}, e.stop(checkResult{name: "semantic router", status: checkFail, detail: firstLine(err.Error())}, "cannot read the bundle")
	}
	defaults, err := semrouter.DefaultValues(k8s)
	if err != nil {
		return semrouter.Takeover{}, e.stop(checkResult{name: "semantic router", status: checkFail, detail: firstLine(err.Error())}, "cannot read the router's values")
	}
	tok, err := semrouter.CheckTakeover(rel, defaults, e.flags.ConvertRouterDefaults)
	var cust *semrouter.ErrCustomised
	switch {
	case errors.As(err, &cust):
		return semrouter.Takeover{}, e.stop(checkResult{name: "semantic router", status: checkFail,
			detail: "installed by helm with values that differ from the ones Darkplum ships: " + strings.Join(cust.Keys, ", "),
			hint: e.unchanged() + ". Taking it over replaces those values with the shipped decisions. Either pass --convert-router-defaults to accept that, " +
				"or keep your helm release and turn the router off in `darkplum init` (deploy then leaves it alone)"}, "customised helm-installed semantic router")
	case err != nil:
		return semrouter.Takeover{}, e.stop(checkResult{name: "semantic router", status: checkFail, detail: firstLine(err.Error())}, "cannot judge the helm-installed router")
	}
	return tok, nil
}

func embeddedK8s() (fs.FS, error) { return fs.Sub(darkplum.Tree(), "k8s") }

// webExposure describes a darkplum-web Service that is published outside the
// cluster, or "" when it is cluster-internal.
func webExposure(svcJSON string) string {
	var s struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Type string `json:"type"`
		} `json:"spec"`
		Status struct {
			LoadBalancer struct {
				Ingress []struct{ Hostname, IP string } `json:"ingress"`
			} `json:"loadBalancer"`
		} `json:"status"`
	}
	if err := jsonUnmarshal(svcJSON, &s); err != nil {
		return "the darkplum-web Service could not be read"
	}
	scheme := s.Metadata.Annotations[lbSchemeAnnotation]
	if s.Spec.Type != "LoadBalancer" && scheme != "internet-facing" {
		return ""
	}
	host := ""
	if len(s.Status.LoadBalancer.Ingress) > 0 {
		host = s.Status.LoadBalancer.Ingress[0].Hostname
		if host == "" {
			host = s.Status.LoadBalancer.Ingress[0].IP
		}
	}
	if scheme == "" {
		scheme = "unspecified scheme"
	}
	d := "darkplum-web is type " + s.Spec.Type + " (" + scheme + ")"
	if host != "" {
		d += " at " + host
	}
	return d
}

// unsignedSources limits hand-given images to the install's own registry: with no
// signature to check, the only thing standing between a typo and a stranger's image
// is that the image must already be in the customer's account, and is read with
// the customer's own login.
func (e *deployEnv) unsignedSources(v verify.Verified, out deployOutputs) error {
	host := func(repo string) string { h, _, _ := strings.Cut(repo, "/"); return h }
	for _, svc := range release.Services {
		src, dst := v.Manifest().Images[svc].Repository, out.Repos[svc]
		if host(src) != host(dst) {
			return e.stop(checkResult{name: "images", status: checkFail,
				detail: fmt.Sprintf("--unsigned-images %s is on %s; unsigned images must already be in the install's registry (%s)", svc, host(src), host(dst)),
				hint:   "push the image to " + dst + " first (or deploy a signed release). Nothing was applied to the cluster"}, "unsigned image from another registry")
		}
	}
	auth, err := e.ecrAuth(out.Region)
	if err != nil {
		return e.stop(checkResult{name: "images", status: checkFail, detail: firstLine(err.Error()), hint: e.loginHint(err.Error())}, "cannot log in to the registry")
	}
	e.srcAuth = auth
	return nil
}

// srcOpts is how the source registry is read: anonymously for a signed release
// (public), with the customer's login for unsigned images.
func (e *deployEnv) srcOpts() []remote.Option {
	if e.srcAuth == nil {
		return nil
	}
	return []remote.Option{remote.WithAuth(e.srcAuth)}
}

// ---- terraform ---------------------------------------------------------------------

const logGroupAddr = "module.eks.module.eks.aws_cloudwatch_log_group.this[0]"

// adoptLogGroup says whether the plan must import the EKS control-plane log group:
// it exists but is not managed, because destroy keeps it on purpose (it holds the
// Kubernetes API audit logs), and a reinstall would otherwise fail creating it. The
// import is an import block in the shipped Terraform, gated by adopt_eks_log_group:
// the `terraform import` command evaluates the whole configuration against the
// state and fails on an empty one. Every status is checked; a failing read is an
// error, never "not there".
func (e *deployEnv) adoptLogGroup(state map[string]bool) (bool, error) {
	lg := "/aws/eks/" + e.rec.ClusterName + "/cluster"
	if state[logGroupAddr] {
		e.row(checkResult{name: "audit log group", status: checkPass, detail: lg + " (in the state)"})
		return false, nil
	}
	out, err := e.aws("aws", runner.ProfileArgs(e.rec.Profile, "logs", "describe-log-groups", "--log-group-name-prefix", lg,
		"--region", e.rec.Region, "--query", "length(logGroups[?logGroupName=='"+lg+"'])", "--output", "text")...)
	if err != nil {
		return false, fmt.Errorf("cannot look for the log group %s: %w", lg, err)
	}
	if strings.TrimSpace(out) != "1" {
		e.row(checkResult{name: "audit log group", status: checkPass, detail: "none to adopt"})
		return false, nil
	}
	e.row(checkResult{name: "audit log group", status: checkPass, detail: "the plan adopts " + lg + " (kept from a previous install)"})
	return true, nil
}

// libraryBucketAddr is the library bucket in the shipped Terraform (the module
// is counted, so the bucket is opt-in); libraryBucketAddrLegacy is where a state
// applied before that holds it, until the next apply's moved block.
const (
	libraryBucketAddr       = "module.library_bucket[0].aws_s3_bucket.this"
	libraryBucketAddrLegacy = "module.library_bucket.aws_s3_bucket.this"
)

// isLibraryBucketAddr says whether a state or plan address is the bucket, at
// either address.
func isLibraryBucketAddr(a string) bool {
	return a == libraryBucketAddr || a == libraryBucketAddrLegacy
}

// libraryBucketStep settles the bucket before the plan. The bucket is opt-in
// (library_bucket_enabled in terraform.tfvars; off for a new install, the Library
// lives in Postgres). It returns whether the plan must adopt a kept bucket.
//
// An install that has a bucket in its state and a terraform.tfvars that does
// not say is refused: the Terraform default would make the plan delete the
// bucket, and the Library in it is not something to lose to a default. Turning
// the bucket off is explicit, and keeps it: the bucket and its configuration
// leave the state (as destroy does) and the api stops writing to it.
func (e *deployEnv) libraryBucketStep(tf tfRunner, state map[string]bool) (bool, error) {
	held := libraryInState(state)
	enabled := e.tfv.LibraryBucket
	tfvars := e.in.TFVars()
	switch {
	case e.tfv.LibraryBucketRaw != "":
		return false, e.stop(checkResult{name: "library bucket", status: checkFail,
			detail: fmt.Sprintf("library_bucket_enabled = %q in %s is not true or false", e.tfv.LibraryBucketRaw, tfvars),
			hint:   "write `library_bucket_enabled = true` or `library_bucket_enabled = false`, then re-run `darkplum deploy`. Nothing was applied"},
			"the library bucket setting is not readable")
	case enabled == nil && len(held) > 0:
		return false, e.stop(checkResult{name: "library bucket", status: checkFail,
			detail: "this install has a Library bucket in its state and " + tfvars + " does not say whether to keep it",
			hint:   "add `library_bucket_enabled = true` to " + tfvars + " to keep writing the Library to the bucket, or `library_bucket_enabled = false` to stop (the bucket and its files are kept in the account, outside Terraform; the Library stays in Postgres). Then re-run `darkplum deploy`. Nothing was applied"},
			"the library bucket needs a decision")
	case enabled == nil || !*enabled:
		if len(held) == 0 {
			if enabled == nil {
				e.noticeKeptBucket(tfvars)
			} else {
				e.row(checkResult{name: "library bucket", status: checkPass, detail: "none: the Library lives in Postgres"})
			}
			return false, nil
		}
		if _, err := tf.Capture(append([]string{"state", "rm"}, held...)...); err != nil {
			printTFDiagnostic(e.out, err)
			return false, e.stop(checkResult{name: "library bucket", status: checkFail, detail: firstLine(err.Error()),
				hint: "library_bucket_enabled = false must take the bucket out of the state, or the plan would delete it with the Library in it. Nothing was applied"},
				"cannot keep the library bucket")
		}
		for _, a := range held {
			delete(state, a)
		}
		e.mutated = true
		e.row(checkResult{name: "library bucket", status: checkPass, detail: "library_bucket_enabled = false: the bucket left the state and is kept with its files; the api stops writing to it"})
		return false, nil
	}
	return e.adoptLibraryBucket(state)
}

// libraryBucketName is <cluster_name>-library-<account_id>, as the Terraform names
// it (main.tf, local.library_bucket_name).
func libraryBucketName(cluster, account string) string { return cluster + "-library-" + account }

// libraryBucketMax is S3's bucket-name limit.
const libraryBucketMax = 63

// libraryAccount is the one account the install is pinned to ("" if several or none).
func libraryAccount(rec install.Record) string {
	if len(rec.AccountIDs) == 1 {
		return rec.AccountIDs[0]
	}
	return ""
}

// bucketGone says an `aws s3api head-bucket` error is the bucket not existing.
func bucketGone(err error) bool {
	m := err.Error()
	return strings.Contains(m, "(404)") || strings.Contains(m, "Not Found") || strings.Contains(m, "NoSuchBucket")
}

// noticeKeptBucket is the default install's look for a bucket a previous
// install of this name left behind (destroy keeps it with the Library in it):
// nothing is adopted without library_bucket_enabled, so the operator is told
// it is there. Not being able to look is a warning, never a stop.
func (e *deployEnv) noticeKeptBucket(tfvars string) {
	acct := libraryAccount(e.rec)
	if acct == "" {
		e.row(checkResult{name: "library bucket", status: checkPass, detail: "none: the Library lives in Postgres"})
		return
	}
	b := libraryBucketName(e.rec.ClusterName, acct)
	_, err := e.aws("aws", runner.ProfileArgs(e.rec.Profile, "s3api", "head-bucket", "--bucket", b, "--expected-bucket-owner", acct, "--region", e.rec.Region)...)
	switch {
	case err == nil:
		e.row(checkResult{name: "library bucket", status: checkWarn, detail: b + " exists from a previous install and is not used: the Library lives in Postgres",
			hint: "to adopt it with the files in it, add `library_bucket_enabled = true` to " + tfvars + " and re-run; to delete it, `darkplum destroy --delete-library-data=" + e.rec.ClusterName + "` once the install is gone"})
	case bucketGone(err):
		e.row(checkResult{name: "library bucket", status: checkPass, detail: "none: the Library lives in Postgres"})
	default:
		e.row(checkResult{name: "library bucket", status: checkWarn, detail: "could not check whether " + b + " was kept by a previous install: " + firstLine(err.Error()),
			hint: "the Library lives in Postgres either way; a 403 means the name belongs to another account, or this session may not read it"})
	}
}

// adoptLibraryBucket says whether the plan must import the library bucket: it
// exists but is not managed, because destroy keeps it on purpose (it holds the
// Library), and a reinstall would otherwise fail creating it. The import is an
// import block in the shipped Terraform gated by adopt_library_bucket, like the
// audit log group's. A bucket that answers but is not this account's, or a failing
// read, is an error, never "not there".
func (e *deployEnv) adoptLibraryBucket(state map[string]bool) (bool, error) {
	acct := libraryAccount(e.rec)
	if acct == "" {
		e.row(checkResult{name: "library bucket", status: checkWarn, detail: "the install is not pinned to one account: not looking for a kept bucket"})
		return false, nil
	}
	b := libraryBucketName(e.rec.ClusterName, acct)
	if state[libraryBucketAddr] || state[libraryBucketAddrLegacy] {
		e.row(checkResult{name: "library bucket", status: checkPass, detail: b + " (in the state)"})
		return false, nil
	}
	_, err := e.aws("aws", runner.ProfileArgs(e.rec.Profile, "s3api", "head-bucket", "--bucket", b, "--expected-bucket-owner", acct, "--region", e.rec.Region)...)
	switch {
	case err == nil:
		e.row(checkResult{name: "library bucket", status: checkPass, detail: "the plan adopts " + b + " (kept from a previous install)"})
		return true, nil
	case bucketGone(err):
		e.row(checkResult{name: "library bucket", status: checkPass, detail: "none to adopt"})
		return false, nil
	}
	return false, fmt.Errorf("cannot tell whether the bucket %s exists: %w (a 403 means the name belongs to another account, or this session may not read it)", b, err)
}

// tail keeps the last few KB of what Terraform printed, to recognise an expired
// session in it after the fact.
type tail struct {
	mu   sync.Mutex
	buf  []byte
	last time.Time
}

func (t *tail) lastWrite() time.Time { t.mu.Lock(); defer t.mu.Unlock(); return t.last }

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = time.Now()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 16<<10 {
		t.buf = t.buf[len(t.buf)-8<<10:]
	}
	return len(p), nil
}

func (t *tail) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.buf) }

func (e *deployEnv) planAndApply(ctx context.Context, tf tfRunner, adoptLogGroup, adoptLibrary bool) error {
	sweepStalePlans(e.in.Dir())
	planPath := filepath.Join(e.in.Dir(), "plan-"+e.now().UTC().Format("20060102T150405Z")+".tfplan")
	defer os.Remove(planPath)
	vf := "-var-file=" + tf.VarFile()

	// A saved plan can hold secrets (the database password). Create it owner-only
	// BEFORE Terraform writes it: Terraform truncates and fills an existing file
	// without widening its mode, so it is never readable by anyone else, not even
	// for the instant between its write and a chmod.
	if err := precreatePrivate(planPath); err != nil {
		return e.stop(checkResult{name: "plan file", status: checkFail, detail: firstLine(err.Error())}, "cannot protect the plan file")
	}
	e.printf("%s\n", sInfo("→ terraform plan"))
	planArgs := []string{"plan", "-input=false", "-out=" + planPath, vf}
	if adoptLogGroup {
		planArgs = append(planArgs, "-var", "adopt_eks_log_group=true")
	}
	if adoptLibrary {
		planArgs = append(planArgs, "-var", "adopt_library_bucket=true")
	}
	if err := e.streamTF(ctx, tf, 4, "plan", planArgs...); err != nil {
		return err
	}
	js, err := tf.Capture("show", "-json", planPath)
	if err != nil {
		printTFDiagnostic(e.out, err)
		return e.stop(checkResult{name: "terraform show", status: checkFail, detail: firstLine(err.Error())}, "cannot read the plan")
	}
	if n, err := changeCount(js); err == nil && n == 0 {
		e.row(checkResult{name: "infrastructure", status: checkPass, detail: "no infrastructure changes"})
		rec := e.rec
		rec.Bundle = e.manifest.Version
		if err := e.in.Save(rec); err != nil {
			e.row(checkResult{name: "install record", status: checkWarn, detail: firstLine(err.Error())})
		}
		return nil
	}
	dangerous, err := destructiveChanges(js)
	if err != nil {
		return e.stop(checkResult{name: "plan", status: checkFail, detail: err.Error()}, "cannot read the plan")
	}
	if adoptLogGroup {
		// Replacing the group while adopting it deletes the audit logs destroy kept,
		// so --confirm-plan does not approve this.
		for _, c := range dangerous {
			if c.Address == logGroupAddr {
				return e.stop(checkResult{name: "audit log group", status: checkFail, detail: "the plan would delete the log group kept from a previous install, and the Kubernetes audit logs in it",
					hint: "see the plan above for what forces the replacement. To start without those logs, export what you need and delete the log group, then re-run. Nothing was applied"}, "the plan would delete the audit logs")
			}
		}
	}
	if adoptLibrary {
		// Replacing the bucket while adopting it deletes the library destroy kept.
		for _, c := range dangerous {
			if isLibraryBucketAddr(c.Address) {
				return e.stop(checkResult{name: "library bucket", status: checkFail, detail: "the plan would delete the library bucket kept from a previous install, and the Library in it",
					hint: "see the plan above for what forces the replacement. Nothing was applied"}, "the plan would delete the library")
			}
		}
	}
	// A plan that creates the cluster while AWS already has one of that name can only
	// end in 409, partway through an apply, and nothing later stops it: while the
	// cluster is still CREATING it does not answer the Kubernetes checks with a 401.
	if plansToCreate(js, clusterAddr) {
		if err := e.stopForClusterOutsideState(); err != nil {
			return err
		}
	}
	if err := e.confirmDestructive(tf, dangerous); err != nil {
		return err
	}

	e.mutated = true
	e.printf("\n%s\n", sInfo("→ terraform apply (a new install takes 15-20 minutes)"))
	if err := e.streamTF(ctx, tf, 4, "apply", "apply", "-input=false", planPath); err != nil {
		return err
	}
	// The workspace remembers which release last applied; a downgrade guard reads it.
	rec := e.rec
	rec.Bundle = e.manifest.Version
	if err := e.in.Save(rec); err != nil {
		e.row(checkResult{name: "install record", status: checkWarn, detail: firstLine(err.Error())})
	}
	e.row(checkResult{name: "infrastructure", status: checkPass, detail: "applied"})
	return nil
}

// precreatePrivate creates path as an empty file only its owner can read or write,
// and fails if anything is already there (a symlink planted at a predictable name
// included: O_EXCL does not follow it).
func precreatePrivate(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// tfStreamOpts shapes one streamTerraform run.
type tfStreamOpts struct {
	// Limit stops the command after this long; 0 is no limit. Apply and destroy have
	// none: killing Terraform mid-resource is worse than waiting, and the heartbeat,
	// Ctrl-C and the post-interrupt backstop already bound a hang. A read-only plan
	// has one.
	Limit time.Duration
	// Quiet keeps Terraform's output off the terminal (it is still kept for the
	// failure summary) and prints the heartbeat on every tick.
	Quiet bool
}

// streamTerraform runs one long Terraform command with its output on out and a
// heartbeat while it is quiet. It returns the tail of what Terraform printed (to
// recognise an expired session or a lock) and why its context ended (nil, canceled or
// deadline exceeded), so the caller can tell a cancel or a timeout from a failure.
func streamTerraform(ctx context.Context, tf tfRunner, out io.Writer, now func() time.Time, heartbeat time.Duration, tag string, force <-chan struct{}, o tfStreamOpts, args ...string) (tl *tail, ctxErr error, err error) {
	if o.Limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Limit)
		defer cancel()
	}
	start := now()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	tl = &tail{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				// Terraform's own output says it is alive; the heartbeat is for quiet stretches.
				if !o.Quiet && time.Since(tl.lastWrite()) < heartbeat {
					continue
				}
				el := now().Sub(start).Round(time.Second)
				fmt.Fprintf(out, "%s\n", sDim(fmt.Sprintf("  %s %dm%02ds", tag, int(el.Minutes()), int(el.Seconds())%60)))
			case <-stop:
				return
			}
		}
	}()
	opts := runner.StreamOptions{Force: force, Waiting: func(d time.Duration) {
		fmt.Fprintf(out, "%s\n", sDim(fmt.Sprintf("  waiting for terraform to finish safely (%dm%02ds since the interrupt); it releases the state lock when it stops. Ctrl-C again to kill it.",
			int(d.Minutes()), int(d.Seconds())%60)))
	}}
	var sink io.Writer = io.MultiWriter(out, tl)
	if o.Quiet {
		sink = tl
	}
	err = tf.Stream(ctx, sink, opts, args...)
	close(stop)
	wg.Wait()
	return tl, ctx.Err(), err
}

// streamTF is streamTerraform for deploy, turning a failure into the row that
// says what to do about it.
func (e *deployEnv) streamTF(ctx context.Context, tf tfRunner, stepNo int, label string, args ...string) error {
	tl, ctxErr, err := streamTerraform(ctx, tf, e.out, e.now, e.heartbeat, fmt.Sprintf("[%d/%d] terraform %s", stepNo, deploySteps, label), e.force, tfStreamOpts{}, args...)
	if err == nil {
		return nil
	}
	hint := "see the output above; the full log is " + e.logPath
	switch {
	case errors.Is(ctxErr, context.Canceled):
		hint = e.interruptedHint()
	case strings.Contains(tl.String(), "Error acquiring the state lock"):
		hint = lockHint(tf, tl.String())
	case gpuLaunchFailed(tl.String()):
		hint = gpuLaunchHint(tl.String())
	default:
		if h := e.loginHint(tl.String()); !strings.HasPrefix(h, "fix the above") {
			hint = h
		}
	}
	e.tfFailureSummary(tl.String())
	return e.stop(checkResult{name: "terraform " + label, status: checkFail, detail: firstLine(err.Error()), hint: hint}, "terraform "+label+" failed")
}

// gpuLaunchFailed says whether Terraform stopped because AWS would not launch the GPU
// nodes: an EKS node group waits until it gives up, about 40 minutes, and the platform
// comes after it. The other node group has a different remedy.
func gpuLaunchFailed(output string) bool {
	return strings.Contains(output, "AsgInstanceLaunchFailures") && strings.Contains(output, "aws_eks_node_group.gpu")
}

// gpuLaunchHint names the reason and the ways forward, one of which needs no GPU. The
// failed node group is tainted, so each way forward replaces it and needs --confirm-plan.
func gpuLaunchHint(output string) string {
	reason := "AWS would not launch the GPU nodes"
	remedy := "See the error above, fix it and re-run `darkplum deploy --confirm-plan`"
	switch {
	case strings.Contains(output, "VcpuLimitExceeded"), strings.Contains(output, "InstanceLimitExceeded"):
		reason = "the account's GPU vCPU quota is too low for these GPU nodes"
		remedy = "Ask AWS for more quota (Service Quotas, EC2, Running On-Demand G and VT instances) or choose a smaller type with `darkplum init --gpu-instance <type>`, then run `darkplum deploy --confirm-plan`"
	case strings.Contains(output, "InsufficientInstanceCapacity"):
		reason = "AWS has no capacity for these GPU nodes in this region right now"
		remedy = "Run `darkplum deploy --confirm-plan` later, or choose another type with `darkplum init --gpu-instance <type>` and run it now"
	}
	return reason + ". The deploy stopped here, so its later steps did not run. " + remedy +
		". To run on Bedrock models with no GPU instead: `darkplum init --mode bedrock`, then `darkplum deploy --confirm-plan`. --confirm-plan approves replacing the failed node group"
}

// tfWithRe finds the resource a Terraform error block names ("with aws_x.y,").
var tfWithRe = regexp.MustCompile(`(?m)^[\s│]*with\s+([^\s,]+),?\s*$`)

// tfFailureSummary repeats, at the end of a long scroll, which resource failed
// and the last lines Terraform printed.
func (e *deployEnv) tfFailureSummary(output string) {
	if m := tfWithRe.FindAllStringSubmatch(output, -1); len(m) > 0 {
		seen := map[string]bool{}
		var rs []string
		for _, x := range m {
			if !seen[x[1]] {
				seen[x[1]] = true
				rs = append(rs, x[1])
			}
		}
		e.printf("      %s\n", sDim("failing resource(s): "+strings.Join(rs, ", ")))
	}
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if len(lines) > 30 {
		lines = lines[len(lines)-30:]
	}
	e.printf("      %s\n", sDim("┌ last lines of terraform's output"))
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			e.printf("      %s\n", sDim("│ "+l))
		}
	}
}

// sweepStalePlans removes saved plans an earlier run left behind (a crash, a
// kill): they can hold secrets and are never reusable.
func sweepStalePlans(dir string) {
	for _, pat := range []string{"plan-*.tfplan", "destroy-*.tfplan"} {
		old, _ := filepath.Glob(filepath.Join(dir, pat))
		for _, f := range old {
			_ = os.Remove(f)
		}
	}
}

// ---- cluster -------------------------------------------------------------------------

type nodeInfo struct {
	Name, OS, Arch string
}

func archSet(nodes []nodeInfo) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range nodes {
		k := n.OS + "/" + n.Arch
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// readyNodes lists the nodes whose Ready condition is True.
func readyNodes(kc *kube.Client, selector string) ([]nodeInfo, error) {
	args := []string{"get", "nodes", "-o", "json"}
	if selector != "" {
		args = append(args, "-l", selector)
	}
	out, err := kc.Run(nil, args...)
	if err != nil {
		return nil, err
	}
	var l struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
			Status   struct {
				Conditions  []struct{ Type, Status string }                `json:"conditions"`
				NodeInfo    struct{ OperatingSystem, Architecture string } `json:"nodeInfo"`
				Allocatable map[string]string                              `json:"allocatable"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := jsonUnmarshal(out, &l); err != nil {
		return nil, errors.New("unexpected answer listing nodes")
	}
	var nodes []nodeInfo
	for _, it := range l.Items {
		for _, c := range it.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				nodes = append(nodes, nodeInfo{Name: it.Metadata.Name, OS: it.Status.NodeInfo.OperatingSystem, Arch: it.Status.NodeInfo.Architecture})
			}
		}
	}
	return nodes, nil
}

// waitNodes waits (10 minutes) for the API to answer and at least one node to be
// Ready. A fresh cluster's API is reachable minutes before its first node joins.
func (e *deployEnv) waitNodes(ctx context.Context, kc *kube.Client) ([]nodeInfo, error) {
	deadline := e.now().Add(10 * time.Minute)
	var last error
	for {
		nodes, err := readyNodes(kc, "")
		if err == nil && len(nodes) > 0 {
			return nodes, nil
		}
		last = err
		if err == nil {
			last = errors.New("no node is Ready yet")
		}
		if e.now().After(deadline) {
			return nil, fmt.Errorf("after 10 minutes: %w", last)
		}
		e.printf("%s\n", sDim("  waiting for a Ready node: "+firstLine(last.Error())))
		if err := e.sleep(ctx, e.poll); err != nil {
			return nil, err
		}
	}
}

// checkArch refuses to go on when a node cannot run an image: the old flow
// built for the build machine's architecture and the pods died with
// "exec format error" after everything else had been applied.
func (e *deployEnv) checkArch(ctx context.Context, v verify.Verified, nodes []nodeInfo) error {
	m := v.Manifest()
	for _, svc := range release.Services {
		have, err := e.platforms(ctx, m.Images[svc])
		if err != nil {
			return e.stop(checkResult{name: "node architecture", status: checkFail, detail: firstLine(err.Error()),
				hint: "cannot read the image's platforms; nothing was applied to the cluster"}, "cannot check image platforms")
		}
		ok := map[string]bool{}
		for _, p := range have {
			ok[p] = true
		}
		for _, n := range nodes {
			if !ok[n.OS+"/"+n.Arch] {
				return e.stop(checkResult{name: "node architecture", status: checkFail,
					detail: fmt.Sprintf("node %s is %s/%s; image %s provides %s", n.Name, n.OS, n.Arch, svc, strings.Join(have, ", ")),
					hint:   "the pods would fail with 'exec format error'. Nothing was applied to the cluster"}, "an image does not run on the nodes")
			}
		}
	}
	e.row(checkResult{name: "node architecture", status: checkPass, detail: strings.Join(archSet(nodes), ", ") + " is provided by every image"})
	return nil
}

// carriedUpstreams reads VLLM_UPSTREAMS from the live gateway: `darkplum models`
// owns that value, and a redeploy must not drop the models added since. No
// gateway yet (or no namespace yet) is "". Any other failure is an error: guessing "none" would drop them.
func carriedUpstreams(kc *kube.Client) (string, error) {
	out, err := kc.Run(nil, "-n", platformNS, "get", "deploy", "darkplum-gateway", "-o", "json")
	if err != nil {
		if kubeNotFound(err, "deployments", "darkplum-gateway") || kubeNoNamespace(err, platformNS) {
			return "", nil
		}
		return "", err
	}
	var o manifests.Object
	if err := jsonUnmarshal(out, &o); err != nil {
		return "", errors.New("unexpected answer reading the gateway")
	}
	v, _ := manifests.EnvValue(o, "VLLM_UPSTREAMS")
	return v, nil
}

// liveDefaultVLLM says whether the default vllm-inference Service exists. No
// Service (or no darkplum-inference namespace yet) is false; any other failure
// is an error, as in carriedUpstreams: guessing "none" would unwire a running model.
func liveDefaultVLLM(kc *kube.Client) (bool, error) {
	_, err := kc.Run(nil, "-n", inferenceNS, "get", "svc", "vllm-inference", "-o", "name")
	switch {
	case err == nil:
		return true, nil
	case kubeNotFound(err, "services", "vllm-inference"), kubeNoNamespace(err, inferenceNS):
		return false, nil
	}
	return false, err
}

// ---- platform --------------------------------------------------------------------------

var rolloutTimeout = map[string]string{"darkplum-api": "300s", "darkplum-gateway": "300s", "darkplum-web": "180s"}

func (e *deployEnv) applyPlatform(ctx context.Context, kc *kube.Client, phases []manifests.Phase, out deployOutputs, images map[string]string) error {
	for _, p := range phases {
		if err := e.checkInterrupt(ctx); err != nil {
			return err
		}
		switch p.Name {
		case manifests.PhaseAPI:
			e.step(9, "Deploy the api (it owns the database schema)")
			// The Secrets the workloads read: between the identities and the first workload.
			if err := e.secrets(kc, out); err != nil {
				return err
			}
		case "namespaces":
			e.step(8, "Apply namespaces, network policies and identities")
		case manifests.PhaseGateway:
			e.step(10, "Deploy the gateway")
		case manifests.PhaseWeb:
			e.step(11, "Deploy the web UI")
		}
		list, err := manifests.JSONList(p.Objects)
		if err != nil {
			return err
		}
		if _, err := kc.Run(list, "apply", "-f", "-"); err != nil {
			if ierr := e.checkInterrupt(ctx); ierr != nil {
				return ierr
			}
			return e.stop(checkResult{name: p.Name, status: checkFail, detail: firstLine(err.Error()),
				hint: e.loginHint(err.Error())}, "kubectl apply failed")
		}
		e.row(checkResult{name: p.Name, status: checkPass, detail: fmt.Sprintf("%d object(s) applied", len(p.Objects))})
		for _, d := range p.Rollouts {
			if err := e.rollout(ctx, kc, d, images); err != nil {
				return err
			}
		}
	}
	return nil
}

// secrets writes the three Secrets the workloads read, by the rules in secrets.go.
func (e *deployEnv) secrets(kc *kube.Client, out deployOutputs) error {
	if err := applyPostgresSecret(kc, platformNS, out.DatabaseURL); err != nil {
		return e.stop(checkResult{name: postgresSecretName, status: checkFail, detail: firstLine(err.Error())}, "cannot write the database secret")
	}
	e.row(checkResult{name: postgresSecretName, status: checkPass, detail: "from the database_url output"})
	for _, s := range []struct {
		name string
		fn   func() (secretOutcome, error)
	}{
		{authSecretName, func() (secretOutcome, error) { return ensureAuthSecret(kc, platformNS, nil) }},
		{userHMACSecretName, func() (secretOutcome, error) { return ensureUserHMAC(kc, platformNS) }},
	} {
		res, err := s.fn()
		if err != nil {
			return e.stop(checkResult{name: s.name, status: checkFail, detail: firstLine(err.Error()),
				hint: "nothing was overwritten; fix kubectl access and re-run"}, "cannot write "+s.name)
		}
		d := "kept"
		switch {
		case res.Created:
			d = "created"
		case len(res.Added) > 0:
			d = "kept; added " + strings.Join(res.Added, ", ")
		}
		e.row(checkResult{name: s.name, status: checkPass, detail: d})
	}
	return nil
}

// rollout waits for one Deployment, then checks that the pods running are on the
// digest that was mirrored: a rollout can finish on the old image when a tag moved.
func (e *deployEnv) rollout(ctx context.Context, kc *kube.Client, deployment string, images map[string]string) error {
	if _, err := kc.Run(nil, "-n", platformNS, "rollout", "status", "deployment/"+deployment, "--timeout="+rolloutTimeout[deployment]); err != nil {
		if ierr := e.checkInterrupt(ctx); ierr != nil {
			return ierr
		}
		e.diagnose(kc, deployment)
		return e.stop(checkResult{name: deployment, status: checkFail, detail: firstLine(err.Error()),
			hint: "the pods did not become ready; their state and logs are above. Nothing else was applied"}, deployment+" did not roll out")
	}
	svc := strings.TrimPrefix(deployment, "darkplum-")
	warn, err := e.checkRunningImage(kc, deployment, images[svc])
	if warn != "" {
		e.row(checkResult{name: deployment, status: checkWarn, detail: warn,
			hint: "the container runtime reports no registry digest for this image, so what is running cannot be compared with the mirrored one; the rollout itself succeeded"})
	}
	if err != nil {
		return e.stop(checkResult{name: deployment, status: checkFail, detail: firstLine(err.Error()),
			hint: "the running pods are not on the image that was mirrored"}, deployment+" runs the wrong image")
	}
	e.row(checkResult{name: deployment, status: checkPass, detail: "rolled out · running " + digestOf(images[svc])})
	return nil
}

func digestOf(ref string) string {
	i := strings.Index(ref, "@")
	if i < 0 {
		return ref
	}
	d := ref[i+1:]
	if len(d) > 19 {
		d = d[:19]
	}
	return d
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
func jsonMarshal(v any) ([]byte, error)   { return json.Marshal(v) }

// checkRunningImage requires every pod of the Deployment that is not terminating
// to run want's digest, as the container runtime reports it.
func (e *deployEnv) checkRunningImage(kc *kube.Client, deployment, want string) (warn string, err error) {
	digest := want[strings.Index(want, "@")+1:]
	out, err := kc.Run(nil, "-n", platformNS, "get", "pods", "-l", "app.kubernetes.io/name="+deployment, "-o", "json")
	if err != nil {
		return "", err
	}
	var l struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				DeletionTimestamp string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				Containers []struct{ Name, Image string } `json:"containers"`
			} `json:"spec"`
			Status struct {
				ContainerStatuses []struct {
					Name    string `json:"name"`
					ImageID string `json:"imageID"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := jsonUnmarshal(out, &l); err != nil {
		return "", errors.New("unexpected answer listing pods")
	}
	seen := 0
	for _, p := range l.Items {
		if p.Metadata.DeletionTimestamp != "" {
			continue
		}
		for _, c := range p.Spec.Containers {
			if c.Image != want {
				continue
			}
			seen++
			got := ""
			for _, s := range p.Status.ContainerStatuses {
				if s.Name == c.Name {
					got = s.ImageID
				}
			}
			switch {
			case strings.Contains(got, digest):
			case !strings.Contains(got, "@sha256:"):
				// A runtime that reports only the image's config id (or nothing): no
				// digest to compare. Warn; the rollout succeeded.
				warn = fmt.Sprintf("pod %s reports image id %q, which carries no registry digest", p.Metadata.Name, got)
			default:
				return "", fmt.Errorf("pod %s runs image id %q, not %s", p.Metadata.Name, got, digest)
			}
		}
	}
	if seen == 0 {
		return "", fmt.Errorf("no running pod of %s uses %s", deployment, want)
	}
	return warn, nil
}

// diagnose prints what a failed rollout looks like from the inside, scoped to the
// Deployment's own pods: each pod's state and events (what `kubectl describe`
// would show), and the last log lines of its current and previous container.
// Best effort.
func (e *deployEnv) diagnose(kc *kube.Client, deployment string) {
	sel := "app.kubernetes.io/name=" + deployment
	e.diag("pods", kc, "-n", platformNS, "get", "pods", "-l", sel, "-o", "wide")
	out, err := kc.Run(nil, "-n", platformNS, "get", "pods", "-l", sel, "-o", "json")
	perPod := false
	if err == nil {
		var l struct {
			Items []struct {
				Metadata struct{ Name string } `json:"metadata"`
			} `json:"items"`
		}
		if jsonUnmarshal(out, &l) == nil {
			perPod = len(l.Items) > 0
			for _, p := range l.Items {
				e.diag("events of "+p.Metadata.Name, kc, "-n", platformNS, "get", "events", "--field-selector", "involvedObject.name="+p.Metadata.Name, "--sort-by=.lastTimestamp")
				e.diag("state of "+p.Metadata.Name, kc, "-n", platformNS, "describe", "pod", p.Metadata.Name)
				// Per pod, because during a roll `logs deployment/x` picks one, usually the
				// healthy old pod, which has nothing to say about why the new one fails.
				e.diag("log of "+p.Metadata.Name+" (previous container)", kc, "-n", platformNS, "logs", p.Metadata.Name, "--tail=30", "--all-containers", "--previous")
				e.diag("log of "+p.Metadata.Name, kc, "-n", platformNS, "logs", p.Metadata.Name, "--tail=30", "--all-containers")
			}
		}
	}
	if !perPod {
		e.diag("log (previous container)", kc, "-n", platformNS, "logs", "deployment/"+deployment, "--tail=30", "--all-containers", "--previous")
		e.diag("log", kc, "-n", platformNS, "logs", "deployment/"+deployment, "--tail=30", "--all-containers")
	}
}

// recordInstall writes the darkplum-install ConfigMap: which release, which
// digests, and whether they were verified. status and the upgrade guard read it.
func (e *deployEnv) recordInstall(kc *kube.Client, v verify.Verified, images map[string]string) error {
	m := v.Manifest()
	b, err := bundle.Embedded()
	if err != nil {
		return err
	}
	data := map[string]string{
		"version": e.manifest.Version, "channel": e.manifest.Channel, "commit": e.manifest.Commit,
		"bundle": b.Hash()[:12], "image-trust": trustWord(v), "time": e.now().UTC().Format(time.RFC3339),
		"images-source-version": m.Version,
	}
	for _, svc := range release.Services {
		data["image-"+svc] = images[svc]
	}
	cm := map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "darkplum-install", "namespace": platformNS,
			"labels": map[string]string{"app.kubernetes.io/part-of": "darkplum", "app.kubernetes.io/managed-by": "darkplum-deploy"}},
		"data": data,
	}
	body, err := jsonMarshal(cm)
	if err != nil {
		return err
	}
	if _, err = kc.Run(body, "apply", "-f", "-"); err != nil {
		return err
	}
	// The same facts on the Deployments, where `status` reads image trust. Metadata
	// only: it does not roll the pods.
	trust := trustWord(v)
	for _, d := range []string{"darkplum-api", "darkplum-gateway", "darkplum-web"} {
		if _, err := kc.Run(nil, "-n", platformNS, "annotate", "deployment/"+d, "--overwrite",
			"darkplum.ai/image-trust="+trust, "darkplum.ai/release="+e.manifest.Version,
			"darkplum.ai/release-channel="+e.manifest.Channel, "darkplum.ai/source-commit="+e.manifest.Commit); err != nil {
			return err
		}
	}
	return nil
}

// ---- GPU model --------------------------------------------------------------------------

const inferenceNS = "darkplum-inference"

// deployGPU installs the NVIDIA device plugin, waits (bounded) for a GPU to be
// allocatable, then deploys the default vLLM model. It never waits for the model:
// loading takes 15-25 minutes and `configure` shows it. An error leaves the
// platform as it is; the caller reports degraded.
func (e *deployEnv) deployGPU(ctx context.Context, kc *kube.Client, fsys fs.FS, out deployOutputs) error {
	plan, err := manifests.GPU(fsys, manifests.GPUInputs{ModelName: out.ModelName, ModelRevision: out.ModelRevision, ServedModelName: out.ServedModel, MaxModelLen: out.MaxModelLen})
	if err != nil {
		return err
	}
	list, err := manifests.JSONList(plan.DevicePlugin)
	if err != nil {
		return err
	}
	if _, err := kc.Run(list, "apply", "-f", "-"); err != nil {
		return fmt.Errorf("device plugin: %w", err)
	}
	e.row(checkResult{name: "nvidia device plugin", status: checkPass, detail: "applied"})

	deadline := e.now().Add(e.flags.GPUWait)
	for {
		nodes, err := readyNodes(kc, "darkplum.ai/node-type=gpu-inference")
		if err != nil {
			return fmt.Errorf("cannot list GPU nodes: %w", err)
		}
		if gpuAllocatable(kc) && len(nodes) > 0 {
			e.row(checkResult{name: "gpu", status: checkPass, detail: fmt.Sprintf("%d GPU node(s) with an allocatable GPU", len(nodes))})
			break
		}
		if e.now().After(deadline) {
			return &noGPUError{fmt.Errorf("no GPU became allocatable within %s", e.flags.GPUWait)}
		}
		e.printf("%s\n", sDim("  waiting for a GPU node to register and report nvidia.com/gpu ..."))
		if err := e.sleep(ctx, e.poll); err != nil {
			return err
		}
	}

	// clusterIP is immutable: a Service from an earlier release that has one must
	// be recreated as headless; one that already is headless is left alone.
	cur, err := kc.Run(nil, "-n", inferenceNS, "get", "svc", "vllm-inference", "-o", "jsonpath={.spec.clusterIP}")
	switch {
	case err == nil:
		if ip := strings.TrimSpace(cur); ip != "" && ip != "None" {
			e.printf("%s\n", sDim("  recreating Service vllm-inference as headless (was ClusterIP "+ip+")"))
			if _, err := kc.Run(nil, "-n", inferenceNS, "delete", "svc", "vllm-inference"); err != nil {
				return err
			}
		}
	case kubeNotFound(err, "services", "vllm-inference"):
	default:
		return err
	}
	wl, err := manifests.JSONList(plan.Workload)
	if err != nil {
		return err
	}
	if _, err := kc.Run(wl, "apply", "-f", "-"); err != nil {
		return fmt.Errorf("vllm: %w", err)
	}
	e.row(checkResult{name: "vllm-inference", status: checkPass, detail: out.ModelName + " as " + out.ServedModel + " (loading; not waited for)"})
	return nil
}

// noGPUError is the one failure of the GPU step that means "the platform is fine,
// there is simply no GPU": it makes the deploy exit 3. Anything else is an error.
type noGPUError struct{ error }

func (n *noGPUError) Unwrap() error { return n.error }

// nodeDiagnostics prints what the CLI can see about a cluster with no Ready node.
func (e *deployEnv) nodeDiagnostics(kc *kube.Client) {
	st, err := e.aws("aws", runner.ProfileArgs(e.rec.Profile, "eks", "describe-cluster", "--name", e.rec.ClusterName, "--region", e.rec.Region,
		"--query", "cluster.status", "--output", "text")...)
	e.printf("      %s\n", sDim("┌ cluster"))
	if err != nil {
		e.printf("      %s\n", sDim("│ (unavailable: "+firstLine(err.Error())+")"))
	} else {
		e.printf("      %s\n", sDim("│ status "+strings.TrimSpace(st)))
	}
	e.diag("nodes", kc, "get", "nodes", "-o", "wide")
	e.asgActivities()
}

// gpuDiagnostics prints what the CLI can see about why no GPU appeared: the GPU
// nodes, the device plugin's pods, and the scaling activities of the node groups.
func (e *deployEnv) gpuDiagnostics(kc *kube.Client) {
	e.diag("GPU nodes", kc, "get", "nodes", "-l", "darkplum.ai/node-type=gpu-inference", "-o", "wide")
	e.diag("device plugin", kc, "-n", "kube-system", "get", "pods", "-l", "name=nvidia-device-plugin-ds", "-o", "wide")
	e.asgActivities()
}

// diag runs one read-only kubectl query and prints its output indented and dim.
func (e *deployEnv) diag(title string, kc *kube.Client, args ...string) {
	out, err := kc.Run(nil, args...)
	e.printf("      %s\n", sDim("┌ "+title))
	if err != nil {
		e.printf("      %s\n", sDim("│ (unavailable: "+firstLine(err.Error())+")"))
		return
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > 30 {
		lines = lines[len(lines)-30:] // the end: events and recent log lines are there
	}
	n := 0
	for _, l := range lines {
		if l != "" {
			e.printf("      %s\n", sDim("│ "+l))
			n++
		}
	}
	if n == 0 {
		e.printf("      %s\n", sDim("│ (nothing)"))
	}
}

// asgActivities prints the recent scaling activities of the cluster's node
// groups: an instance that cannot launch (quota, capacity, a missing subnet) says
// so there, and nowhere in Kubernetes.
func (e *deployEnv) asgActivities() {
	prof := func(args ...string) []string { return runner.ProfileArgs(e.rec.Profile, args...) }
	names, err := e.aws("aws", prof("autoscaling", "describe-auto-scaling-groups", "--region", e.rec.Region, "--query",
		"AutoScalingGroups[?Tags[?Key=='eks:cluster-name' && Value=='"+e.rec.ClusterName+"']].AutoScalingGroupName", "--output", "text")...)
	e.printf("      %s\n", sDim("┌ node group scaling activities"))
	if err != nil {
		e.printf("      %s\n", sDim("│ (unavailable: "+firstLine(err.Error())+")"))
		return
	}
	for _, name := range strings.Fields(names) {
		out, err := e.aws("aws", prof("autoscaling", "describe-scaling-activities", "--region", e.rec.Region, "--auto-scaling-group-name", name,
			"--max-items", "5", "--query", "Activities[].[StatusCode,StatusMessage]", "--output", "text")...)
		if err != nil {
			e.printf("      %s\n", sDim("│ "+name+": (unavailable: "+firstLine(err.Error())+")"))
			continue
		}
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if l != "" {
				e.printf("      %s\n", sDim("│ "+name+": "+l))
			}
		}
	}
}

// gpuAllocatable reports whether any GPU node advertises at least one nvidia.com/gpu.
func gpuAllocatable(kc *kube.Client) bool {
	out, err := kc.Run(nil, "get", "nodes", "-l", "darkplum.ai/node-type=gpu-inference", "-o", `jsonpath={range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}`)
	if err != nil {
		return false
	}
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" && l != "0" {
			return true
		}
	}
	return false
}

// layer1 runs the IAM self-test. A role that is wider or narrower than the install
// says is a failure; being unable to ask IAM is a warning.
func (e *deployEnv) layer1(ctx context.Context, out deployOutputs) (failed bool) {
	rep, err := e.iam(ctx, iamcheck.Outputs{GatewayRoleARN: out.GatewayRoleARN, InferenceRegion: out.InferenceRegion, BedrockInvokeARNs: out.InvokeARNs,
		APIRoleARN: out.APIRoleARN, LibraryStoreURL: out.LibraryStoreURL, LibraryBucketEnabled: out.LibraryBucketEnabled})
	var sim *iamcheck.SimulationError
	if errors.As(err, &sim) || (err != nil && len(rep.Checks) == 0) {
		e.row(checkResult{name: "layer 1 (IAM)", status: checkWarn, detail: firstLine(err.Error()),
			hint: "could not ask IAM what the gateway role may do (needs iam:SimulatePrincipalPolicy); the allowlist was not verified"})
		return false
	}
	for _, c := range rep.Checks {
		st := checkPass
		if !c.Pass {
			st = checkFail
		}
		e.row(checkResult{name: "layer 1 (IAM)", status: st, detail: fmt.Sprintf("%s: expected %s, got %s", c.Resource, c.Expect, c.Got)})
	}
	return !rep.Passed()
}
