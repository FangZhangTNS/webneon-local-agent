package state

import (
	"encoding/json"
	"strings"
	"testing"

	"webllm-local-agent/internal/protocol"
)

func TestAccountBindingMismatchRequiresFreshIdentityProbe(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		change     func(*protocol.AccountProbeResult)
	}{
		{"email", "ACCOUNT_EMAIL_MISMATCH", func(r *protocol.AccountProbeResult) { r.Email = "other@example.com" }},
		{"profile", "ACCOUNT_PROFILE_MISMATCH", func(r *protocol.AccountProbeResult) { r.ProfileID = "work" }},
		{"slot", "AUTH_USER_MISMATCH", func(r *protocol.AccountProbeResult) { r.AuthUser, r.ActualAuthUser = 1, acctIntPtr(1) }},
		{"redirect", "AUTH_USER_MISMATCH", func(r *protocol.AccountProbeResult) { r.ActualAuthUser = acctIntPtr(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := NewAccountPool(dir)
			good := protocol.AccountProbeResult{AccountID: "acct-u0", Email: "owner@example.com", SignedIn: true, ActualAuthUser: acctIntPtr(0), IsNeon: true, Layout: "textbox", Plan: "pro"}
			a, _, err := p.ApplyProbeResult(good, false)
			if err != nil || a.Status != protocol.AccountStatusActive {
				t.Fatal(a, err)
			}
			for _, slot := range []string{"lease", "running"} {
				if _, err := p.SelectForWorker(slot, a.ID); err != nil {
					t.Fatal(err)
				}
			}
			release := p.HoldWorker("running", a.ID)
			bad := good
			tc.change(&bad)
			if _, created, err := p.ApplyProbeResult(bad, false); created || err == nil || !strings.HasPrefix(err.Error(), tc.code+":") || strings.Contains(err.Error(), "@") {
				t.Fatalf("mismatch: created=%t error=%v", created, err)
			}
			if _, ok := p.AccountForSlot("lease"); ok {
				t.Fatal("stale affinity retained")
			}
			if _, ok := p.AccountForSlot("running"); !ok {
				t.Fatal("lost running turn lease")
			}
			release()
			check := func() {
				t.Helper()
				got, ok := p.Get(a.ID)
				if !ok || got.Email != a.Email || got.ProfileID != a.ProfileID || got.AuthUser != a.AuthUser || got.Plan != a.Plan || got.IsNeon || got.Layout != "" || got.Status != protocol.AccountStatusNeedsLogin || got.LastError != tc.code {
					t.Fatalf("invalid binding: %+v", got)
				}
				if _, err := p.PreviewWorker(a.ID, nil, nil); err == nil {
					t.Fatal("preview admitted invalid binding")
				}
				if _, err := p.SelectForWorker("new", ""); err == nil {
					t.Fatal("manual selection admitted invalid binding")
				}
				if _, err := p.SelectForWorkerSticky("sticky", a.ID); err == nil {
					t.Fatal("sticky selection admitted invalid binding")
				}
				if snap := p.Snapshot(true, ""); snap.Stats.Healthy != 0 || snap.Stats.NeedsLogin != 1 || snap.Stats.ActiveWorkers != 0 {
					t.Fatal(snap)
				}
			}
			check()
			p = NewAccountPool(dir)
			p.RecordSuccess(a.ID)
			if _, err := p.ClearCooldown(a.ID, true); err != nil {
				t.Fatal(err)
			}
			if _, err := p.BatchAction([]string{a.ID}, "reset_status", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Upsert(protocol.AccountUpsertRequest{ID: a.ID, Status: "ready", IsNeon: acctBoolPtr(true)}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.ApplyDiscovery(good); err != nil {
				t.Fatal(err)
			}
			check()
			for _, change := range []func(*protocol.AccountProbeResult){
				func(r *protocol.AccountProbeResult) { r.ActualAuthUser = nil },
				func(r *protocol.AccountProbeResult) { r.CheckedAt = "2000-01-01T00:00:00Z" },
				func(r *protocol.AccountProbeResult) { r.Email = "" },
				func(r *protocol.AccountProbeResult) { r.SignedIn = false },
				func(r *protocol.AccountProbeResult) { r.Captcha = true },
				func(r *protocol.AccountProbeResult) { r.Error = "EXT_TIMEOUT" },
				func(r *protocol.AccountProbeResult) { r.Layout = "" },
			} {
				partial := good
				change(&partial)
				_, _, _ = p.ApplyProbeResult(partial, false)
				check()
			}
			if restored, _, err := p.ApplyProbeResult(good, false); err != nil || restored.Status != protocol.AccountStatusActive || restored.LastError != "" {
				t.Fatal(restored, err)
			}
			if _, err := NewAccountPool(dir).SelectForWorker("restored", a.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAccountScanConflictInvalidatesSlotBeforeEmailLookup(t *testing.T) {
	for _, passive := range []bool{false, true} {
		p := NewAccountPool(t.TempDir())
		for slot, email := range []string{"owner@example.com", "second@example.com"} {
			if _, _, err := p.ApplyProbeResult(protocol.AccountProbeResult{AuthUser: slot, Email: email, SignedIn: true, IsNeon: true, Layout: "textbox"}, true); err != nil {
				t.Fatal(err)
			}
		}
		conflict := protocol.AccountProbeResult{AuthUser: 0, Email: "second@example.com", SignedIn: true, IsNeon: true, Layout: "textbox"}
		if passive {
			_, _, _ = p.ApplyDiscovery(conflict)
		} else {
			_, _, _ = p.ApplyProbeResult(conflict, true)
		}
		a, _ := p.Get("acct-u0")
		b, _ := p.Get("acct-u1")
		if a.Email != "owner@example.com" || a.BindingError != "ACCOUNT_EMAIL_MISMATCH" || b.AuthUser != 1 || b.BindingError != "" || !b.IsNeon {
			t.Fatal(a, b)
		}
		if _, err := p.UpdatePolicy(protocol.AccountPolicyUpdateRequest{Strategy: acctStrPtr(protocol.PoolStrategyLeastBusy)}); err != nil {
			t.Fatal(err)
		}
		if got, err := p.SelectForWorker("fresh", ""); err != nil || got.ID != b.ID {
			t.Fatal(got, err)
		}
	}
}

func TestAccountPoolVerificationAndWorkerLeases(t *testing.T) {
	dir := t.TempDir()
	p := NewAccountPool(dir)
	const id = "acct-u0"
	check := func(status string, healthy, active, busy, unverified, workers int) {
		t.Helper()
		s := p.Snapshot(true, "test")
		if len(s.Accounts) != 1 || s.Policy.ActiveAccountID != id || s.Accounts[0].Status != status ||
			s.Stats.Healthy != healthy || s.Stats.Active != active || s.Stats.Busy != busy ||
			s.Stats.Unverified != unverified || s.Stats.ActiveWorkers != workers || len(s.Accounts[0].ActiveWorkers) != workers {
			t.Fatalf("expected status %s; snapshot: %+v", status, s)
		}
	}
	if protocol.NormalizeAccountStatus(" UNVERIFIED ") != protocol.AccountStatusUnverified {
		t.Fatal("unverified status was not preserved")
	}
	if _, err := p.UpdatePolicy(protocol.AccountPolicyUpdateRequest{MaxConcurrentPerAccount: acctIntPtr(1)}); err != nil {
		t.Fatal(err)
	}
	if a, err := p.SelectForWorker("lease", ""); err != nil || a.ID != id {
		t.Fatalf("seed must still support initial scheduling: %+v %v", a, err)
	}
	check("unverified", 0, 0, 0, 1, 1)
	p.ReleaseWorker("lease")
	p.RecordSuccess(id)
	check("unverified", 0, 0, 0, 1, 0)
	for _, probe := range []protocol.AccountProbeResult{
		{Error: "EXT_TIMEOUT"}, {SignedIn: true, IsNeon: true}, {SignedIn: true, Layout: "textbox"},
	} {
		probe.AccountID = id
		a, _, err := p.ApplyProbeResult(probe, false)
		if err != nil || a.Status != "unverified" {
			t.Fatalf("partial probe marked slot ready: %+v %v", a, err)
		}
		check("unverified", 0, 0, 0, 1, 0)
	}
	if _, _, err := p.ApplyProbeResult(protocol.AccountProbeResult{AccountID: id, SignedIn: true, IsNeon: true, Layout: "textbox"}, false); err != nil {
		t.Fatal(err)
	}
	p = NewAccountPool(dir)
	check("active", 1, 1, 0, 0, 0)
	if _, err := p.SelectForWorker("lease", id); err != nil {
		t.Fatal(err)
	}
	check("busy", 1, 0, 1, 0, 1)
	p.ReleaseWorker("lease")
	a, err := p.Upsert(protocol.AccountUpsertRequest{ID: id, AuthUser: acctIntPtr(1)})
	if err != nil || a.Status != "unverified" {
		t.Fatalf("rebound slot inherited verification: %+v %v", a, err)
	}
	p.MarkCooldown(id, "test", 1)
	check("cooldown", 0, 0, 0, 0, 0)
	if n, err := p.ClearCooldown(id, true); n != 1 || err != nil {
		t.Fatalf("clear cooldown: %d %v", n, err)
	}
	check("unverified", 0, 0, 0, 1, 0)
	p.MarkNeedsLogin(id, "signed out")
	check("needs_login", 0, 0, 0, 0, 0)
}

func TestAccountPoolUnverifiedExportAndManualSelection(t *testing.T) {
	p := NewAccountPool(t.TempDir())
	a, err := p.Upsert(protocol.AccountUpsertRequest{AuthUser: acctIntPtr(1), IsNeon: acctBoolPtr(true), Status: "ready"})
	if err != nil || a.Status != "unverified" {
		t.Fatalf("manual upsert: %+v %v", a, err)
	}
	if selected, err := p.SwitchActive(a.ID); err != nil || selected.Status != "unverified" {
		t.Fatalf("manual selection: %+v %v", selected, err)
	}
	raw, err := p.ExportJSON()
	if err != nil {
		t.Fatal(err)
	}
	var export protocol.AccountPoolExport
	if err := json.Unmarshal(raw, &export); err != nil || len(export.Accounts) != 2 {
		t.Fatalf("export: %s %v", raw, err)
	}
	for _, acct := range export.Accounts {
		if acct.Status != "unverified" {
			t.Fatalf("exported placeholder: %+v", acct)
		}
	}
	if _, _, err := p.ApplyProbeResult(protocol.AccountProbeResult{AccountID: "acct-u0", SignedIn: true, IsNeon: true, Layout: "textbox"}, false); err != nil {
		t.Fatal(err)
	}
	s := p.Snapshot(true, "")
	if s.Accounts[0].Status != "ready" || s.Stats.Active != 0 || s.Stats.Healthy != 1 || s.Stats.Unverified != 1 || s.Policy.ActiveAccountID != a.ID {
		t.Fatalf("verification changed the manual selection: %+v", s)
	}
}
