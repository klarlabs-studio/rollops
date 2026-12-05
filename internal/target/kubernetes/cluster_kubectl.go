package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/security"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// kubectlCluster drives a cluster through the external kubectl binary. No
// client-go is compiled into the Rollops core.
type kubectlCluster struct {
	kubeconfig   string // explicit kubeconfig file (multi-cluster: per-target credentials)
	context      string
	namespace    string
	namespaceUID string
	resource     string // e.g. deployment/api
	pruneVal     string // target label value
	pruneOwner   string
	healthCond   string // explicit status.conditions type to gate on (CRDs)
}

func newKubectl(s spec, ref string, conf security.Confinement) (*kubectlCluster, error) {
	ns := s.str("namespace")
	if ns == "" {
		ns = "default"
	}
	// Namespace confinement: reject an out-of-scope namespace before any kubectl
	// call so a tenant repo cannot act in another tenant's namespace. Surfaces as
	// a target build error → per-target / rollout failure.
	if err := conf.CheckNamespace(ns); err != nil {
		return nil, fmt.Errorf("kubernetes: target %q: %w", ref, err)
	}

	kubeconfig := s.str("kubeconfig")
	kctx := s.str("context")
	alias, hasAlias := s["cluster"]
	rawUID, hasUID := s["clusterNamespaceUID"]
	var uid string
	if hasAlias || hasUID {
		name, _ := alias.(string)
		uid, _ = rawUID.(string)
		if name == "" || uid == "" || kubeconfig != "" || kctx != "" || conf.ClusterConfined() {
			return nil, errors.New("kubernetes: named cluster is incompatible with the target configuration or confinement")
		}
		cluster, expected, err := config.ResolveCluster(name, ns)
		if err != nil || uid != expected {
			return nil, errors.New("kubernetes: reviewed cluster registration changed or is unavailable")
		}
		kubeconfig, kctx = cluster.Kubeconfig, cluster.Context
	}
	// Cluster confinement: ignore repo-supplied kubeconfig/context so a tenant
	// repo cannot select another cluster or credential file — the daemon uses its
	// own ambient/in-cluster credentials only. Confinement wins over repo values.
	if conf.ClusterConfined() {
		if kubeconfig != "" || kctx != "" {
			fmt.Fprintf(os.Stderr, "rollops: target %q: ROLLOPS_CONFINE_TARGET_CLUSTER set — ignoring repo-supplied kubeconfig/context\n", ref)
		}
		kubeconfig = ""
		kctx = ""
	}

	owner := ""
	if s.boolVal("releaseManifest") {
		owner = releaseOwner(ref, ns, s.str("resource"))
	}
	return &kubectlCluster{
		kubeconfig:   kubeconfig,
		context:      kctx,
		namespace:    ns,
		namespaceUID: uid,
		resource:     s.str("resource"),
		pruneVal:     labelValue(ref),
		pruneOwner:   owner,
		healthCond:   s.str("healthCondition"),
	}, nil
}

// ReviewedClusterRunner runs kubectl with the same destination guard as the
// workload driver. The Gateway API controller uses it for the same namespace.
func ReviewedClusterRunner(alias, namespace, uid string) (func(context.Context, []byte, ...string) (string, error), error) {
	if alias == "" || namespace == "" || uid == "" {
		return nil, errors.New("kubernetes: named cluster identity is incomplete")
	}
	c, err := newKubectl(spec{"cluster": alias, "namespace": namespace, "clusterNamespaceUID": uid},
		alias, security.ConfinementFromEnv(os.Getenv))
	if err != nil {
		return nil, err
	}
	return c.run, nil
}

func (k *kubectlCluster) baseArgs() []string {
	args := []string{}
	// kubeconfig + context together let one daemon drive many clusters, each with
	// its own credentials file, without a central cluster registry.
	if k.kubeconfig != "" {
		args = append(args, "--kubeconfig", k.kubeconfig)
	}
	if k.context != "" {
		args = append(args, "--context", k.context)
	}
	if k.namespace != "" {
		args = append(args, "-n", k.namespace)
	}
	return args
}

func (k *kubectlCluster) run(ctx context.Context, stdin []byte, args ...string) (string, error) {
	if k.namespaceUID != "" {
		out, err := k.runKubectl(ctx, nil, "get", "namespace", k.namespace, "-o", "jsonpath={.metadata.uid}")
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", errors.New("kubernetes: reviewed namespace identity could not be confirmed")
		}
		if strings.TrimSpace(out) != k.namespaceUID {
			return "", errors.New("kubernetes: reviewed namespace identity changed")
		}
	}
	return k.runKubectl(ctx, stdin, args...)
}

func (k *kubectlCluster) runKubectl(ctx context.Context, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append(k.baseArgs(), args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return out.String(), ctx.Err()
		}
		return out.String(), fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// Preflight asks the API server whether this manifest would apply, changing
// nothing.
//
// `--dry-run=server` runs the whole admission path — RBAC, validation,
// mutating and validating webhooks, CRD schema — and returns the same error a
// real apply would. That makes it a stronger check than a
// SelfSubjectAccessReview, which answers only the authorisation half: a
// manifest can be permitted and still rejected by a webhook or a missing CRD.
//
// The manifest is labelled first, exactly as Apply labels it, because the
// label is part of what gets submitted and a policy could reject on it.
func (k *kubectlCluster) Preflight(ctx context.Context, manifest []byte) error {
	labeled, err := markManifest(manifest, k.pruneVal, k.pruneOwner)
	if err != nil {
		return fmt.Errorf("kubernetes: label target resources: %w", err)
	}
	if _, err := k.run(ctx, labeled, "apply", "--dry-run=server", "-f", "-"); err != nil {
		return err
	}
	return nil
}

// MiddlewareExists reports whether a Traefik Middleware CR is live. Used by
// dangling-reference warnings (#182): an Ingress that names a Middleware which
// is neither in the apply batch nor already on the cluster is almost always a
// mistake, and the only way to know the second half is to ask.
//
// Absence is not an error — NotFound means "not live". Other kubectl failures
// (RBAC, unreachable API) return false with the error so the caller can choose
// to warn rather than assume the Middleware exists.
func (k *kubectlCluster) MiddlewareExists(ctx context.Context, namespace, name string) (bool, error) {
	if namespace == "" || name == "" {
		return false, nil
	}
	_, err := k.run(ctx, nil, "get", "middleware.traefik.io/"+name, "-n", namespace, "-o", "name")
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "notfound") || strings.Contains(msg, "not found") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// AmbientMiddlewareExists checks Middleware presence with the daemon's ambient
// kubectl credentials (in-cluster config). Warn paths that do not hold a
// per-target Cluster use this.
func AmbientMiddlewareExists(ctx context.Context, namespace, name string) (bool, error) {
	k := &kubectlCluster{}
	return k.MiddlewareExists(ctx, namespace, name)
}

func (k *kubectlCluster) Apply(ctx context.Context, manifest []byte, stamp applyStamp) error {
	labeled, err := markManifest(manifest, k.pruneVal, k.pruneOwner)
	if err != nil {
		return fmt.Errorf("kubernetes: label target resources: %w", err)
	}
	if _, err := k.run(ctx, labeled, "apply", "-f", "-"); err != nil {
		return err
	}
	// One annotate call, so the checksum and the key that produced it land
	// together or not at all. A key stamped without its checksum would replay a
	// result for a state the cluster is not in.
	_, err = k.run(ctx, nil, "annotate", "--overwrite", k.resource,
		ChecksumAnnotation+"="+stamp.checksum,
		KeyAnnotation+"="+stamp.key,
		requestAnnotation+"="+stamp.requestDigest)
	return err
}

func (k *kubectlCluster) LiveChecksum(ctx context.Context) (string, error) {
	return k.annotation(ctx, ChecksumAnnotation)
}

func (k *kubectlCluster) LiveStamp(ctx context.Context) (applyStamp, error) {
	path := annotationPath(ChecksumAnnotation) + `{"\t"}` + annotationPath(KeyAnnotation) + `{"\t"}` + annotationPath(requestAnnotation)
	out, err := k.readAnnotations(ctx, path)
	if err != nil || out == "" {
		return applyStamp{}, err
	}
	fields := strings.Split(out, "\t")
	if len(fields) != 3 {
		return applyStamp{}, fmt.Errorf("kubernetes: malformed apply stamp")
	}
	return applyStamp{checksum: fields[0], key: fields[1], requestDigest: fields[2]}, nil
}

func annotationPath(name string) string {
	return `{.metadata.annotations.` + strings.ReplaceAll(name, ".", `\.`) + `}`
}

func (k *kubectlCluster) annotation(ctx context.Context, name string) (string, error) {
	out, err := k.readAnnotations(ctx, annotationPath(name))
	return strings.TrimSpace(out), err
}

func (k *kubectlCluster) readAnnotations(ctx context.Context, path string) (string, error) {
	out, err := k.run(ctx, nil, "get", k.resource, "-o", "jsonpath="+path)
	if err != nil && isNotFound(err) {
		return "", nil
	}
	return out, err
}

// unreachableMarkers are what kubectl prints when it could not get an answer
// from the API server at all, as opposed to an answer that the resource is
// unhealthy.
var unreachableMarkers = []string{
	"Unable to connect to the server",
	"The connection to the server",
	"connection refused",
	"i/o timeout",
	"TLS handshake timeout",
	"(ServiceUnavailable)",
	"(InternalError)",
	"the server is currently unable to handle the request",
}

// isUnreachable reports whether a kubectl error means the API server did not
// answer. A health check that cannot reach it has no verdict; reporting
// "unhealthy" failed the gate and auto-rolled-back healthy deploys.
func isUnreachable(err error) bool {
	msg := err.Error()
	for _, m := range unreachableMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// isNotFound reports whether a kubectl error is the API server saying the
// resource does not exist, as opposed to failing to answer at all.
func isNotFound(err error) bool {
	return strings.Contains(err.Error(), "(NotFound)")
}

// CompareApply checks all desired objects against the API server's
// dry-run result with admission and defaulting applied.
func (k *kubectlCluster) CompareApply(ctx context.Context, manifest []byte, ignore []string) (bool, error) {
	labeled, err := markManifest(manifest, k.pruneVal, k.pruneOwner)
	if err != nil {
		return false, err
	}
	live, err := k.liveObjects(ctx, labeled)
	if err != nil || live == "" {
		return false, err
	}
	projected, err := k.run(ctx, labeled, "apply", "--dry-run=server", "-f", "-", "-o", "json")
	if err != nil {
		return false, err
	}
	return equivalentApplyObjects(live, projected, ignore), nil
}

func (k *kubectlCluster) liveObjects(ctx context.Context, manifest []byte) (string, error) {
	out, err := k.run(ctx, manifest, "get", "-f", "-", "-o", "json")
	if err != nil {
		if isNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("kubernetes: read live objects: %w", err)
	}
	return out, nil
}

// rolloutKinds are the workload kinds `kubectl rollout status` understands.
var rolloutKinds = map[string]bool{
	"deployment": true, "deploy": true, "deployments": true,
	"statefulset": true, "sts": true, "statefulsets": true,
	"daemonset": true, "ds": true, "daemonsets": true,
}

func resourceKind(resource string) string {
	kind := resource
	if i := strings.IndexByte(resource, '/'); i >= 0 {
		kind = resource[:i]
	}
	return strings.ToLower(strings.TrimSpace(kind))
}

// Healthy reports whether the managed resource is ready. Standard workload kinds
// use `kubectl rollout status`; any other kind (a CRD) is assessed from its
// status.conditions, the way Argo CD's health checks gate on a resource's Ready/
// Available/Succeeded condition. An explicit healthCondition also requires that
// the named condition is present and true.
func (k *kubectlCluster) Healthy(ctx context.Context) (bool, string, error) {
	if rolloutKinds[resourceKind(k.resource)] {
		out, err := k.run(ctx, nil, "rollout", "status", k.resource, "--timeout="+k.rolloutWait(ctx))
		if err != nil {
			if ctx.Err() != nil || isUnreachable(err) || isReadDenied(err) {
				return false, "", fmt.Errorf("kubernetes: health: %w", err)
			}
			return false, strings.TrimSpace(out), nil
		}
		if k.healthCond == "" {
			return true, "", nil
		}
	}
	return k.conditionHealthy(ctx)
}

// defaultProgressDeadline is Kubernetes' own default for a Deployment's
// spec.progressDeadlineSeconds, used for kinds that have no such field.
const defaultProgressDeadline = 600

// rolloutWait bounds `kubectl rollout status` by the resource's own progress
// deadline rather than a fixed 30 seconds.
//
// A rollout that is still progressing is not failing: old pods draining
// through their termination grace period routinely take longer than 30s, and
// treating that as unhealthy aborted healthy canaries and triggered
// auto-rollback. Kubernetes already defines failure for a Deployment — it
// marks Progressing=False with ProgressDeadlineExceeded — and `rollout status`
// returns as soon as that happens, so waiting up to the deadline costs nothing
// when a rollout genuinely fails and only waits when one is still healthy.
func (k *kubectlCluster) rolloutWait(ctx context.Context) string {
	deadline := defaultProgressDeadline
	if out, err := k.run(ctx, nil, "get", k.resource, "-o", "jsonpath={.spec.progressDeadlineSeconds}"); err == nil {
		if n, perr := strconv.Atoi(strings.TrimSpace(out)); perr == nil && n > 0 {
			deadline = n
		}
	}
	return strconv.Itoa(deadline+30) + "s"
}

type statusCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// conditionHealthy assesses health from the resource's status.conditions. It
// looks for the configured condition type (or, by default, the first of Ready /
// Available / Succeeded present): True is healthy, False is unhealthy with the
// reason/message, any other value is treated as still progressing. A resource
// with no conditions is considered healthy when no explicit type was configured.
func (k *kubectlCluster) conditionHealthy(ctx context.Context) (bool, string, error) {
	out, err := k.run(ctx, nil, "get", k.resource, "-o", "jsonpath={.status.conditions}")
	if err != nil {
		if ctx.Err() != nil || isUnreachable(err) || isReadDenied(err) {
			return false, "", fmt.Errorf("kubernetes: health: %w", err)
		}
		return false, strings.TrimSpace(out), nil
	}
	return evalConditions(out, k.healthCond)
}

// evalConditions is the pure assessment of a status.conditions JSON array
// (kubectl jsonpath output) against the desired condition type.
func evalConditions(raw, healthCond string) (bool, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if healthCond != "" {
			return false, fmt.Sprintf("condition %q not found", healthCond), nil
		}
		return true, "", nil // no conditions to assess
	}
	var conds []statusCondition
	if err := json.Unmarshal([]byte(raw), &conds); err != nil {
		return false, fmt.Sprintf("parse status.conditions: %v", err), nil
	}
	wanted := []string{healthCond}
	if healthCond == "" {
		wanted = []string{"Ready", "Available", "Succeeded"}
	}
	for _, want := range wanted {
		for _, c := range conds {
			if !strings.EqualFold(c.Type, want) {
				continue
			}
			switch {
			case strings.EqualFold(c.Status, "True"):
				return true, "", nil
			case strings.EqualFold(c.Status, "False"):
				return false, conditionReason(c), nil
			default:
				return false, fmt.Sprintf("%s is %s (progressing)", c.Type, c.Status), nil
			}
		}
	}
	if healthCond != "" {
		return false, fmt.Sprintf("condition %q not found", healthCond), nil
	}
	return false, "no Ready/Available/Succeeded condition present", nil
}

func conditionReason(c statusCondition) string {
	switch {
	case c.Reason != "" && c.Message != "":
		return c.Reason + ": " + c.Message
	case c.Message != "":
		return c.Message
	case c.Reason != "":
		return c.Reason
	default:
		return c.Type + " is False"
	}
}

// Diff runs `kubectl diff` of the manifest against live state. kubectl exits
// non-zero (1) when differences exist, with the diff on stdout — that is not an
// error here, it is the result.
func (k *kubectlCluster) Diff(ctx context.Context, manifest []byte) (string, error) {
	// Diff what Apply would send. Apply labels every resource with PruneLabel,
	// and that label lands in last-applied-configuration; diffing the unlabelled
	// manifest therefore shows the label's removal on every in-sync target,
	// which reads as drift where there is none.
	if labeled, err := markManifest(manifest, k.pruneVal, k.pruneOwner); err == nil {
		manifest = labeled
	}
	out, err := k.run(ctx, manifest, "diff", "-f", "-")
	// kubectl diff exits 1 when there are differences and >1 on an error. A
	// failed diff prints nothing to stdout, so ignoring the exit status read
	// every failure as "in sync" — trusted as a verified rollback baseline and
	// as "already at desired" by Apply.
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return "", fmt.Errorf("kubernetes: diff: %w", err)
	}
	// Empty diff = in sync; return "" so the caller/UI owns the "no changes"
	// copy rather than treating a human message as diff content.
	if strings.TrimSpace(out) == "" {
		return "", nil
	}
	return out, nil
}

// Resources lists the managed workload and its child pods as an ownership tree
// (Deployment → Pods), each with a ready summary.
func (k *kubectlCluster) Resources(ctx context.Context) ([]targetv1.Resource, error) {
	out, err := k.run(ctx, nil, "get", k.resource,
		"-o", "jsonpath={.kind}|{.metadata.name}|{.metadata.namespace}|{.status.readyReplicas}/{.status.replicas}|{.spec.selector.matchLabels}")
	if err != nil {
		return nil, fmt.Errorf("kubernetes: list resources: %w", err)
	}
	parts := strings.SplitN(strings.TrimSpace(out), "|", 5)
	if len(parts) < 4 || parts[1] == "" {
		return nil, nil
	}
	ns := parts[2]
	if ns == "" {
		ns = k.namespace
	}
	root := targetv1.Resource{Kind: parts[0], Name: parts[1], Namespace: ns, Status: "ready " + parts[3]}
	tree := []targetv1.Resource{root}

	// Child pods, selected by the workload's matchLabels.
	if len(parts) == 5 {
		if sel := selectorFromMatchLabels(parts[4]); sel != "" {
			tree = append(tree, k.pods(ctx, ns, sel, root.Name)...)
		}
	}
	return tree, nil
}

func (k *kubectlCluster) pods(ctx context.Context, ns, selector, parent string) []targetv1.Resource {
	out, err := k.run(ctx, nil, "get", "pods", "-n", ns, "-l", selector,
		"-o", `jsonpath={range .items[*]}{.metadata.name}|{.status.phase}|{.status.containerStatuses[0].ready}{"\n"}{end}`)
	if err != nil {
		return nil
	}
	var pods []targetv1.Resource
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "|")
		if len(f) < 2 || f[0] == "" {
			continue
		}
		status := f[1]
		if len(f) > 2 && f[2] == "true" {
			status += " · ready"
		}
		pods = append(pods, targetv1.Resource{Kind: "Pod", Name: f[0], Namespace: ns, Status: status, Parent: parent})
	}
	return pods
}

// selectorFromMatchLabels turns `{"app":"web","tier":"fe"}` into `app=web,tier=fe`.
func selectorFromMatchLabels(j string) string {
	j = strings.TrimSpace(j)
	if j == "" || j == "{}" {
		return ""
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(j), &m); err != nil {
		return ""
	}
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func isReadDenied(err error) bool {
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "forbidden") || strings.Contains(detail, "unauthorized")
}
