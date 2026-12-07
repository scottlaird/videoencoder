package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scottlaird/videoencoder/internal/cluster/conf"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
)

// TestMain lets the test binary stand in for videoencoder on the far
// end of a fake ssh: with VIDEOENCODER_TEST_MAIN set, it runs main.
func TestMain(m *testing.M) {
	if os.Getenv("VIDEOENCODER_TEST_MAIN") != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestClusterInitEnrollRemove(t *testing.T) {
	masterDir, masterConf := t.TempDir(), t.TempDir()
	var out strings.Builder
	ctx := context.Background()
	if err := runCluster(ctx, []string{"init", "--dir", masterDir, "--conf", masterConf, "--addr", "master.example,127.0.0.1"}, nil, &out, io.Discard); err != nil {
		t.Fatalf("init: %v", err)
	}
	var m conf.Master
	if err := conf.Load(filepath.Join(masterConf, conf.MasterFile), &m); err != nil || m.Address != "https://master.example:8443" {
		t.Errorf("master.yaml address = %q, %v", m.Address, err)
	}
	for _, f := range []string{pki.CAKeyFile, pki.CACertFile, pki.ServerKeyFile, pki.ServerCert, pki.KeyFile, pki.RoleCertFile(pki.RoleClient), pki.RegistryFile} {
		if !conf.Exists(filepath.Join(masterDir, f)) {
			t.Errorf("init didn't write %s", f)
		}
	}
	if err := runCluster(ctx, []string{"init", "--dir", masterDir, "--conf", masterConf, "--addr", "x"}, nil, io.Discard, io.Discard); err == nil {
		t.Error("a second init = nil, want a refusal")
	}
	if err := runCluster(ctx, []string{"init", "--reissue", "--dir", masterDir, "--conf", masterConf, "--addr", "newmaster.example"}, nil, io.Discard, io.Discard); err != nil {
		t.Errorf("init --reissue: %v", err)
	}
	server, err := pki.LoadCert(filepath.Join(masterDir, pki.ServerCert))
	if err != nil || len(server.DNSNames) != 1 || server.DNSNames[0] != "newmaster.example" {
		t.Errorf("reissued server certificate names = %v, %v", server.DNSNames, err)
	}

	// Enroll a "remote" host through a fake ssh that runs this test
	// binary as videoencoder, with its own config directories.
	hostDir, hostConf := t.TempDir(), t.TempDir()
	bin := t.TempDir()
	fake := filepath.Join(bin, "ssh")
	script := "#!/bin/sh\nshift; shift\nexport VIDEOENCODER_TEST_MAIN=1\nexec /bin/sh -c \"$* --dir " + hostDir + " --conf " + hostConf + "\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = runCluster(ctx, []string{"enroll", "--dir", masterDir, "--conf", masterConf, "--ssh", fake, "--remote", self, "scott@render1.example"}, nil, &out, os.Stderr)
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if !strings.Contains(out.String(), "Enrolled worker/render1") {
		t.Errorf("enroll output:\n%s", out.String())
	}
	if !conf.Exists(filepath.Join(hostDir, pki.RoleCertFile(pki.RoleWorker))) || !conf.Exists(filepath.Join(hostConf, conf.WorkerFile)) {
		t.Error("enroll didn't leave a certificate and worker.yaml on the host")
	}

	out.Reset()
	if err := runCluster(ctx, []string{"list", "--dir", masterDir}, nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"master", "worker/render1", "valid"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list doesn't mention %q:\n%s", want, out.String())
		}
	}
	if err := runCluster(ctx, []string{"remove", "--dir", masterDir, "render1"}, nil, io.Discard, io.Discard); err != nil {
		t.Errorf("remove: %v", err)
	}
	if err := runCluster(ctx, []string{"remove", "--dir", masterDir, "render1"}, nil, io.Discard, io.Discard); err == nil {
		t.Error("removing twice = nil, want an error")
	}
}

func TestShortName(t *testing.T) {
	for in, want := range map[string]string{"render1": "render1", "scott@Render1.example.com": "render1", "fs2-new.lan": "fs2-new"} {
		if got := shortName(in); got != want {
			t.Errorf("shortName(%q) = %q, want %q", in, got, want)
		}
	}
}
