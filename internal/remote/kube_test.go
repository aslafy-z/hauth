package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func kubeSpecForTest() Spec {
	return Spec{Harness: "claude", Place: PlaceKubernetes, Access: AccessFull, Context: "home",
		Image: "example.com/hauth-sandbox:1", Repo: "https://example.com/me/a-repository-with-quite-a-long-name.git"}
}

func TestResolveKubernetes(t *testing.T) {
	m, _, _ := newTest(t)
	s, err := m.Resolve(kubeSpecForTest())
	if err != nil {
		t.Fatal(err)
	}
	if s.Namespace != "default" || s.Dir != "/home/agent/projects/a-repository-with-quite-a-long-name" {
		t.Errorf("spec = %+v", s)
	}
	if n := len(containerName(s.ID())); n > 52 {
		t.Errorf("name is %d characters long", n)
	}
	other := s
	other.Context = "work"
	if other.ID() == s.ID() {
		t.Error("two clusters share an ID")
	}
	for name, change := range map[string]func(*Spec){
		"no context":     func(s *Spec) { s.Context = "" },
		"flag context":   func(s *Spec) { s.Context = "--kubeconfig=x" },
		"bad namespace":  func(s *Spec) { s.Namespace = "a b" },
		"no repository":  func(s *Spec) { s.Repo = "" },
		"no image":       func(s *Spec) { s.Image = "" }, // a development build has none published
		"host + context": func(s *Spec) { s.Place = PlaceHost },
	} {
		bad := kubeSpecForTest()
		change(&bad)
		if got, err := m.Resolve(bad); err == nil {
			t.Errorf("%s accepted: %+v", name, got)
		}
	}
	// The unit is the only record: everything must survive it.
	unit, err := m.render(s)
	if err != nil {
		t.Fatal(err)
	}
	back, ok := parseSpec(unit)
	if !ok || back != s {
		t.Errorf("parsed %+v, want %+v", back, s)
	}
}

func TestManifest(t *testing.T) {
	m, _, _ := newTest(t)
	s, err := m.Resolve(kubeSpecForTest())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := s.manifest(1)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Spec struct {
			Template struct {
				Spec struct {
					AutomountServiceAccountToken *bool
					SecurityContext              struct{ RunAsNonRoot bool }
					Containers                   []struct{ Command []string }
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	pod := doc.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the agent gets a cluster token")
	}
	if !pod.SecurityContext.RunAsNonRoot || !slices.Contains(pod.Containers[0].Command, "--keep") {
		t.Errorf("pod = %+v", pod)
	}
}

// Its Claude is the one of its pod.
func TestClusterAgentWithoutClaudeHere(t *testing.T) {
	m, f, home := newTest(t)
	if err := os.Remove(filepath.Join(home, ".local", "bin", "claude")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	s := kubeSpecForTest()
	s.Dir = "/home/agent/shop"
	unit, err := m.render(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mkdir(t, m.unitDir()), unitName(s.ID())), []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
	f.show = "Id=" + unitName(s.ID()) + "\nActiveState=activating\nSubState=start\n"
	f.log = "error: the image cannot be pulled\n"
	if r := only(t, m); r.State != StateRetrying || r.NeedsCLI || r.Why != "the image cannot be pulled" {
		t.Errorf("%+v", r)
	}
	if am, err := m.Update(s.ID()); err == nil {
		t.Errorf("an update runs %q", am.Argv)
	}
}

func TestWatchPod(t *testing.T) {
	const (
		pulling  = `{"status":{"phase":"Pending","containerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff"}}}]}}`
		notReady = `{"status":{"phase":"Running","containerStatuses":[{"ready":false,"state":{"running":{}}}]}}`
		ready    = `{"status":{"phase":"Running","containerStatuses":[{"ready":true,"state":{"running":{}}}]}}`
	)
	m, _, _ := newTest(t)
	s, err := m.Resolve(kubeSpecForTest())
	if err != nil {
		t.Fatal(err)
	}
	answers := []string{pulling, notReady, ready, "", ready, notReady}
	run := func(_ context.Context, name string, args ...string) (string, string, int, error) {
		if name != "kubectl" || args[0] != "--context" || args[1] != "home" {
			t.Fatalf("ran %s %q without the chosen context", name, args)
		}
		if slices.Contains(args, "exec") {
			return "", "", 1, nil // not signed in
		}
		a := answers[0]
		answers = answers[1:]
		if a == "" {
			return "", "timeout", 1, nil
		}
		return a, "", 0, nil
	}
	var states []string
	var out strings.Builder
	err = WatchPod(context.Background(), s, run, func(state string) { states = append(states, state) }, io.Writer(&out), time.Millisecond)
	if err == nil || len(answers) != 0 {
		t.Errorf("err = %v with %d answers left, want an end when the agent stops", err, len(answers))
	}
	if want := []string{"STATUS=" + statusNeedsLogin, "STATUS=\nREADY=1"}; !slices.Equal(states, want) {
		t.Errorf("states = %q, want %q", states, want)
	}
	for _, want := range []string{"ImagePullBackOff", "waiting for a sign-in", "cluster: timeout"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestClusters(t *testing.T) {
	m, _, home := newTest(t)
	bin := filepath.Join(home, ".local", "bin")
	t.Setenv("PATH", bin)
	t.Setenv("KUBECONFIG", "")
	m.cfg.Runner = func(_ context.Context, name string, args ...string) (string, string, int, error) {
		return "home\nwork\n", "", 0, nil
	}
	t.Setenv("HAUTH_SANDBOX_IMAGE", "registry.example/sandbox:1")
	if got := m.Clusters(context.Background()); got != nil {
		t.Errorf("without kubectl: %v", got)
	}
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := m.Clusters(context.Background()); len(got) != 2 {
		t.Errorf("clusters = %v", got)
	}
	s, err := m.Resolve(Spec{Harness: "claude", Dir: "https://example.com/me/shop", Place: PlaceKubernetes, Context: "home"})
	if err != nil || s.Image != "registry.example/sandbox:1" {
		t.Errorf("%+v, %v", s, err)
	}
	t.Setenv("HAUTH_SANDBOX_IMAGE", "")
	if got := m.Clusters(context.Background()); got != nil {
		t.Errorf("without an image: %v", got)
	}
}

// The page shows neither the image nor the runtime class.
func TestResolveChangeKeepsWhatThePageOmits(t *testing.T) {
	m, _, _ := newTest(t)
	m.cfg.Stream = func(context.Context, io.Writer, string, string, ...string) error { return nil }
	t.Setenv("HAUTH_SANDBOX_IMAGE", "registry.example/default:1")
	old := kubeSpecForTest()
	old.Runtime, old.Kubeconfig, old.Kubectl, old.Name = "gvisor", "/home/me/lab.yaml", "/opt/kubectl", "shop"
	if _, err := m.Add(context.Background(), old, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, err := m.ResolveChange(Spec{Harness: "claude", Place: PlaceKubernetes, Access: AccessAsk, Context: "home", Dir: old.Repo})
	if err != nil {
		t.Fatal(err)
	}
	if s.Runtime != old.Runtime || s.Image != old.Image || s.Kubeconfig != old.Kubeconfig || s.Kubectl != old.Kubectl || s.Name != old.Name || s.Access != AccessAsk {
		t.Errorf("%+v", s)
	}
	// Another place starts from its own defaults.
	s, err = m.ResolveChange(Spec{Harness: "claude", Place: PlaceKubernetes, Access: AccessAsk, Context: "work", Dir: old.Repo})
	if err != nil || s.Runtime != "" || s.Image != "registry.example/default:1" {
		t.Errorf("%+v, %v", s, err)
	}
}

// A cluster that is gone must not hold the other agents up.
func TestChangesInAClusterEndSoon(t *testing.T) {
	m, _, _ := newTest(t)
	s, err := m.Resolve(kubeSpecForTest())
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	m.cfg.Stream = func(_ context.Context, _ io.Writer, _, _ string, args ...string) error {
		calls = append(calls, args)
		return nil
	}
	if err := errors.Join(m.deploy(t.Context(), s, true, io.Discard), m.scale(t.Context(), s, 0), m.restartPod(t.Context(), s), m.undeploy(t.Context(), s)); err != nil {
		t.Fatal(err)
	}
	for _, args := range calls {
		if !slices.Contains(args, answerSoon) {
			t.Errorf("may wait for minutes: %q", args)
		}
	}
	if len(calls) != 4 {
		t.Errorf("%d calls", len(calls))
	}
}
