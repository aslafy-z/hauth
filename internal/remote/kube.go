package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/version"
)

// PlaceKubernetes runs the remote as a StatefulSet of one pod in a cluster.
// The systemd unit on this host only watches it: the agent keeps running when
// this host is off.
const PlaceKubernetes = "kubernetes"

const (
	kubeHome = "/home/agent" // home inside the pod, on its volume
	kubeUID  = 1000
	// servingFile exists in the pod while the vendor's server runs.
	servingFile = "/tmp/hauth-serving"
	kubePoll    = 10 * time.Second
	kubeMisses  = 6
	serveRetry  = 90 * time.Second
)

var releaseVersion = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

var kubeName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// Kubectl reports why clusters cannot be used from here, or nil. kubectl
// brings every way of signing in to a cluster, so hauth has none of its own.
func (m *Manager) Kubectl() error {
	if _, err := exec.LookPath("kubectl"); err != nil {
		return errors.New("clusters need kubectl on this host")
	}
	return nil
}

// FindKubectl records what the caller's own shell uses to reach clusters, for
// the services that run without that shell's environment.
func (s *Spec) FindKubectl(home string) error {
	bin, err := exec.LookPath("kubectl")
	if err != nil {
		return errors.New("clusters need kubectl on this host")
	}
	if bin, err = filepath.Abs(bin); err != nil {
		return err
	}
	if !slices.Contains(strings.Split(servicePath(home), ":"), filepath.Dir(bin)) {
		s.Kubectl = bin
	}
	var files []string
	for f := range strings.SplitSeq(os.Getenv("KUBECONFIG"), ":") {
		if f == "" {
			continue
		}
		if f, err = filepath.Abs(f); err != nil {
			return err
		}
		files = append(files, f)
	}
	s.Kubeconfig = strings.Join(files, ":")
	return nil
}

// kubectl starts a kubectl command line. The context is always spelled out:
// the current one may point at a cluster nobody meant to touch.
func (s Spec) kubectl(args ...string) []string {
	argv := []string{"kubectl"}
	if s.Kubectl != "" {
		argv[0] = s.Kubectl
	}
	if s.Kubeconfig != "" {
		argv = append([]string{"env", "KUBECONFIG=" + s.Kubeconfig}, argv...)
	}
	return append(append(argv, "--context", s.Context, "--namespace", s.Namespace), args...)
}

func (s Spec) pod() string { return containerName(s.ID()) + "-0" }

func (s Spec) resolveKube() (Spec, error) {
	if s.Harness != "claude" {
		return s, fmt.Errorf("%s cannot run in a cluster yet", s.Harness)
	}
	if s.Repo == "" {
		return s, errors.New("in a cluster, give the https:// address of a repository: this host's folders are not there")
	}
	if s.Context == "" {
		return s, errors.New("name the cluster with --context (kubectl config get-contexts lists them)")
	}
	if strings.HasPrefix(s.Context, "-") {
		return s, errors.New("the context cannot start with a dash")
	}
	if s.Namespace == "" {
		s.Namespace = "default"
	}
	if !kubeName.MatchString(s.Namespace) {
		return s, fmt.Errorf("%q is not a namespace", s.Namespace)
	}
	if s.Image == "" {
		if s.Image = publishedImage(); s.Image == "" {
			return s, errors.New("name the image to run with --image: this build of hauth has no published one")
		}
	}
	name, err := repoName(s.Repo)
	if err != nil {
		return s, err
	}
	s.Dir = path.Join(kubeHome, "projects", name)
	return s, nil
}

// Clusters lists the kubectl contexts an agent could run in: none without
// kubectl, or without an image for the pods.
func (m *Manager) Clusters(ctx context.Context) []string {
	var s Spec
	if m.RunsAgents() || publishedImage() == "" || s.FindKubectl(m.cfg.Home) != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _, code, err := m.cfg.Runner(ctx, "kubectl", "config", "get-contexts", "--output=name")
	if err != nil || code != 0 {
		return nil
	}
	return strings.Fields(out)
}

// publishedImage is the sandbox image released along with this hauth, or the
// one HAUTH_SANDBOX_IMAGE names, for clusters that only pull from their own
// registry.
func publishedImage() string {
	if image := os.Getenv("HAUTH_SANDBOX_IMAGE"); image != "" {
		return image
	}
	if !releaseVersion.MatchString(version.Version) {
		return ""
	}
	return publishedName + ":" + version.Version
}

const publishedName = "ghcr.io/aslafy-z/hauth-sandbox"

type object = map[string]any

// manifest describes the pod: the agent's user, its own volume as home, no
// access to the cluster's API, and a readiness that says whether the vendor's
// server is up.
func (s Spec) manifest(pods int) ([]byte, error) {
	labels := object{"app.kubernetes.io/name": "hauth", "app.kubernetes.io/instance": s.ID(), "app.kubernetes.io/managed-by": "hauth"}
	pod := object{
		"automountServiceAccountToken":  false,
		"enableServiceLinks":            false,
		"terminationGracePeriodSeconds": 30,
		"securityContext": object{
			"runAsUser": kubeUID, "runAsGroup": kubeUID, "runAsNonRoot": true,
			"fsGroup": kubeUID, "fsGroupChangePolicy": "OnRootMismatch",
			"seccompProfile": object{"type": "RuntimeDefault"},
		},
		"containers": []any{object{
			"name":    "agent",
			"image":   s.Image,
			"command": append(s.serveArgs(), "--keep"),
			"env": []any{object{"name": "HOME", "value": kubeHome}, object{"name": "PATH", "value": servicePath(kubeHome)},
				object{"name": gitSystem, "value": authorConfig(kubeHome)}},
			"volumeMounts": []any{object{"name": "home", "mountPath": kubeHome}},
			"resources":    object{"requests": object{"cpu": "100m", "memory": "512Mi"}},
			"readinessProbe": object{"periodSeconds": 5, "failureThreshold": 1,
				"exec": object{"command": []string{"/usr/bin/test", "-e", servingFile}}},
		}},
	}
	if s.Runtime != "" {
		pod["runtimeClassName"] = s.Runtime
	}
	return json.Marshal(object{
		"apiVersion": "apps/v1",
		"kind":       "StatefulSet",
		"metadata":   object{"name": containerName(s.ID()), "labels": labels},
		"spec": object{
			"replicas":    pods,
			"serviceName": containerName(s.ID()),
			"selector":    object{"matchLabels": object{"app.kubernetes.io/instance": s.ID()}},
			// Removing the agent removes its login and clone with it.
			"persistentVolumeClaimRetentionPolicy": object{"whenDeleted": "Delete", "whenScaled": "Retain"},
			"template":                             object{"metadata": object{"labels": labels}, "spec": pod},
			"volumeClaimTemplates": []any{object{
				"metadata": object{"name": "home"},
				"spec": object{"accessModes": []string{"ReadWriteOnce"},
					"resources": object{"requests": object{"storage": "20Gi"}}},
			}},
		},
	})
}

// answerSoon bounds the changes in a cluster that does not answer: they hold
// the lock of all agents.
const answerSoon = "--request-timeout=10s"

func (m *Manager) deploy(ctx context.Context, s Spec, runs bool, out io.Writer) error {
	pods := 0
	if runs {
		pods = 1
	}
	doc, err := s.manifest(pods)
	if err != nil {
		return err
	}
	argv := s.kubectl("apply", answerSoon, "--filename", "-")
	return m.stream(ctx, out, string(doc), argv[0], argv[1:]...)
}

func (m *Manager) undeploy(ctx context.Context, s Spec) error {
	argv := s.kubectl("delete", answerSoon, "statefulset", containerName(s.ID()), "--ignore-not-found", "--timeout=60s")
	return m.stream(ctx, io.Discard, "", argv[0], argv[1:]...)
}

// scale stops the pod, or lets it run again. Its volume stays.
func (m *Manager) scale(ctx context.Context, s Spec, pods int) error {
	argv := s.kubectl("scale", answerSoon, "statefulset/"+containerName(s.ID()), fmt.Sprintf("--replicas=%d", pods))
	return m.stream(ctx, io.Discard, "", argv[0], argv[1:]...)
}

// restartPod makes the cluster start the pod afresh.
func (m *Manager) restartPod(ctx context.Context, s Spec) error {
	argv := s.kubectl("delete", answerSoon, "pod", s.pod(), "--ignore-not-found", "--wait=false")
	return m.stream(ctx, io.Discard, "", argv[0], argv[1:]...)
}

// kubeTool runs a command in the pod, on a terminal.
func (s Spec) kubeTool(command ...string) []string {
	return append(s.kubectl("exec", "--stdin", "--tty", s.pod(), "--"), command...)
}

// Notify tells systemd about the state of a unit; see sd_notify(3).
type Notify func(state string)

const statusNeedsLogin = "needs sign-in"

// WatchPod follows a remote's pod for as long as it serves. It reports ready
// once the vendor's server is up and returns when it no longer is, so the unit
// on this host shows the state of the agent in the cluster.
func WatchPod(ctx context.Context, s Spec, run common.Runner, notify Notify, out io.Writer, poll time.Duration) error {
	if poll == 0 {
		poll = kubePoll
	}
	kubectl := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		argv := s.kubectl(append([]string{"--request-timeout=15s"}, args...)...)
		stdout, stderr, code, err := run(ctx, argv[0], argv[1:]...)
		if err == nil && code != 0 {
			err = errors.New(strings.TrimSpace(stderr))
		}
		return stdout, err
	}
	serving, misses, said := false, 0, ""
	say := func(what string) {
		if what != said {
			fmt.Fprintln(out, what)
			said = what
		}
	}
	for {
		raw, err := kubectl("get", "pod", s.pod(), "--output=json")
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			say("cluster: " + err.Error())
			// The agent goes on without us; do not call a short cut an end.
			if misses++; serving && misses >= kubeMisses {
				return errors.New("lost sight of the pod")
			}
		default:
			misses = 0
			ready, why := podState([]byte(raw))
			if serving && !ready {
				return errors.New("the agent stopped serving")
			}
			if ready && !serving {
				serving = true
				notify("STATUS=\nREADY=1")
			}
			if !ready && why == "" {
				if _, err := kubectl("exec", s.pod(), "--", "/usr/bin/test", "-s", kubeHome+"/.claude/.credentials.json"); err != nil {
					why = "waiting for a sign-in"
					notify("STATUS=" + statusNeedsLogin)
				} else {
					why = "starting"
					notify("STATUS=")
				}
			}
			if !ready {
				say(why)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(poll):
		}
	}
}

// podState reports whether the vendor's server is up and, when the container
// itself is not running, why.
func podState(raw []byte) (ready bool, why string) {
	var pod struct {
		Status struct {
			Phase             string
			Conditions        []struct{ Type, Status, Message string }
			ContainerStatuses []struct {
				Ready bool
				State struct {
					Running *struct{}
					Waiting *struct{ Reason, Message string }
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &pod); err != nil {
		return false, "unreadable answer from the cluster"
	}
	for _, c := range pod.Status.ContainerStatuses {
		if c.State.Running != nil {
			return c.Ready, ""
		}
		if w := c.State.Waiting; w != nil {
			return false, strings.TrimSpace(w.Reason + " " + w.Message)
		}
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == "PodScheduled" && c.Status != "True" {
			return false, "not scheduled: " + c.Message
		}
	}
	return false, "pod " + strings.ToLower(pod.Status.Phase)
}

// keepServing runs serve again each time it ends, so that a pod waiting for
// its first sign-in stays up and can be entered.
func keepServing(ctx context.Context, out io.Writer, serve func() error) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()
	for {
		err := serve()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			fmt.Fprintln(out, err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(serveRetry):
		}
	}
}

func (s Spec) kubeMethod(id, title string, timeout time.Duration, command ...string) adapter.Method {
	return adapter.Method{ID: id, Title: title, Timeout: timeout, Argv: s.kubeTool(command...)}
}

// Containerfile returns how to build hauth's sandbox image for a registry:
// the one used on this host, plus the hauth binary found in the build context.
func Containerfile() string {
	return containerfile + "COPY hauth /usr/local/bin/hauth\n" +
		fmt.Sprintf("RUN useradd --uid %d --create-home agent\nUSER %d:%d\nWORKDIR %s\n", kubeUID, kubeUID, kubeUID, kubeHome)
}

func (m *Manager) kubeSpec(id string) (Spec, error) {
	s, err := m.known(id)
	if err != nil {
		return s, err
	}
	if s.Place != PlaceKubernetes {
		return s, fmt.Errorf("%s does not run in a cluster", id)
	}
	return s, nil
}

// Watch is what the unit of a cluster remote runs.
func (m *Manager) Watch(ctx context.Context, id string, notify Notify, out io.Writer) error {
	s, err := m.kubeSpec(id)
	if err != nil {
		return err
	}
	return WatchPod(ctx, s, m.cfg.Runner, notify, out, 0)
}

// repoName returns the folder name git would clone an address into.
func repoName(repo string) (string, error) {
	u, err := parseRepo(repo)
	if err != nil {
		return "", err
	}
	name := strings.TrimSuffix(filepath.Base(u.Path), ".git")
	if name == "" || strings.HasPrefix(name, ".") || name == "/" {
		return "", fmt.Errorf("%q does not name a repository", repo)
	}
	return name, nil
}
