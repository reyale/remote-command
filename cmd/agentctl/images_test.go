//go:build docker

package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestDeleteOldImages(t *testing.T) {
	build := func(dockerfile string) string {
		p := exec.Command("docker", "build", "-q", "-")
		p.Stdin = strings.NewReader(dockerfile)
		out, err := p.Output()
		if err != nil {
			t.Fatal(err)
		}
		id := strings.TrimSpace(string(out))
		t.Cleanup(func() { exec.Command("docker", "rmi", id).Run() })
		return id
	}
	exists := func(id string) bool { return exec.Command("docker", "image", "inspect", id).Run() == nil }
	old := build("FROM scratch\nLABEL agentctl.image=base test=old\nENV A=1\n")
	used := build("FROM scratch\nLABEL agentctl.image=base test=used\nENV A=2\n")
	other := build("FROM scratch\nLABEL test=other\nENV A=3\n")
	c, err := exec.Command("docker", "create", used, "x").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exec.Command("docker", "rm", strings.TrimSpace(string(c))).Run() })
	if n := deleteOldImages(); n < 1 {
		t.Errorf("deleted %d", n)
	}
	if exists(old) || !exists(used) || !exists(other) {
		t.Errorf("old kept: %v, one in use kept: %v, someone else's kept: %v", exists(old), exists(used), exists(other))
	}
}
