package update

import (
	"fmt"
	"testing"
)

func warningRunner() (*Runner, *[]string) {
	var logged []string
	r := &Runner{
		Client: &Client{RequireSignature: true},
		Logf: func(format string, args ...any) {
			logged = append(logged, fmt.Sprintf(format, args...))
		},
	}
	return r, &logged
}

func TestSignatureAllowsSameFailureLogsOnce(t *testing.T) {
	r, logged := warningRunner()
	const tag = "v1.0.0"

	for i := 0; i < 2; i++ {
		if r.signatureAllows(tag, SigMissing) {
			t.Fatalf("call %d: SigMissing allowed with RequireSignature", i+1)
		}
	}
	if got := len(*logged); got != 1 {
		t.Fatalf("same failure twice logged %d lines, want 1: %q", got, *logged)
	}
}

func TestSignatureAllowsLogsAgainAfterOK(t *testing.T) {
	r, logged := warningRunner()
	const tag = "v1.0.0"

	if r.signatureAllows(tag, SigMissing) {
		t.Fatal("first SigMissing allowed with RequireSignature")
	}
	if !r.signatureAllows(tag, SigOK) {
		t.Fatal("SigOK refused")
	}
	if r.signatureAllows(tag, SigMissing) {
		t.Fatal("second SigMissing allowed with RequireSignature")
	}
	if got := len(*logged); got != 2 {
		t.Fatalf("Missing, OK, Missing logged %d lines, want 2: %q", got, *logged)
	}
}

func TestSignatureAllowsLogsWhenProblemChanges(t *testing.T) {
	r, logged := warningRunner()
	const tag = "v1.0.0"

	if r.signatureAllows(tag, SigMissing) {
		t.Fatal("SigMissing allowed with RequireSignature")
	}
	if r.signatureAllows(tag, SigBad) {
		t.Fatal("SigBad allowed with RequireSignature")
	}
	if got := len(*logged); got != 2 {
		t.Fatalf("Missing then Bad logged %d lines, want 2: %q", got, *logged)
	}
}

func TestSignatureAllowsReturns(t *testing.T) {
	r, _ := warningRunner()
	const tag = "v1.0.0"

	if !r.signatureAllows(tag, SigOK) {
		t.Fatal("SigOK was refused")
	}
	for _, sig := range []string{SigMissing, SigBad, SigNoKeys} {
		if r.signatureAllows(tag, sig) {
			t.Fatalf("%s was allowed with RequireSignature", sig)
		}
	}

	loose, _ := warningRunner()
	loose.Client.RequireSignature = false
	if !loose.signatureAllows(tag, SigMissing) {
		t.Fatal("SigMissing refused without RequireSignature")
	}
	if !loose.signatureAllows(tag, SigBad) {
		t.Fatal("SigBad refused without RequireSignature")
	}
}
