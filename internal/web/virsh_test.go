package web

import "testing"

func TestParseVirshListGerman(t *testing.T) {
	out := ` Id   Name         Status    Titel
----------------------------------------------
 1    guest-a      laufend   Example A
 2    guest-b      laufend   Example B
 6    guest-c      laufend   Example C (php)
`
	vms := parseVirshList(out)
	if len(vms) != 3 {
		t.Fatalf("len=%d want 3: %+v", len(vms), vms)
	}
	if vms[0].ID != 1 || vms[0].Name != "guest-a" || vms[0].Status != "laufend" || vms[0].Title != "Example A" {
		t.Fatalf("row0=%+v", vms[0])
	}
	if vms[2].ID != 6 || vms[2].Name != "guest-c" || vms[2].Title != "Example C (php)" {
		t.Fatalf("row2=%+v", vms[2])
	}
}

func TestParseVirshListEnglish(t *testing.T) {
	out := ` Id   Name      Status    Title
----------------------------------------
 10   web01     running   Web frontend
 11   db01      running   Database
`
	vms := parseVirshList(out)
	if len(vms) != 2 {
		t.Fatalf("len=%d want 2: %+v", len(vms), vms)
	}
	if vms[0].ID != 10 || vms[0].Name != "web01" || vms[0].Status != "running" || vms[0].Title != "Web frontend" {
		t.Fatalf("row0=%+v", vms[0])
	}
	if vms[1].Name != "db01" {
		t.Fatalf("row1=%+v", vms[1])
	}
}

func TestParseVirshListEnglishEmpty(t *testing.T) {
	out := ` Id   Name   Status   Title
-------------------------------
`
	if vms := parseVirshList(out); len(vms) != 0 {
		t.Fatalf("want empty, got %+v", vms)
	}
}

func TestWithoutVirshProgram(t *testing.T) {
	SetVirshOverview(true, "virsh-running")
	t.Cleanup(func() { SetVirshOverview(false, "") })

	in := []Service{
		{Name: "sshd", Type: 3},
		{Name: "virsh-running", Type: 7},
		{Name: "other-program", Type: 7},
	}
	out := withoutVirshProgram(in)
	if len(out) != 2 || out[1].Name != "other-program" {
		t.Fatalf("%+v", out)
	}
}

func TestAttachVirshOverviewDisabled(t *testing.T) {
	SetVirshOverview(false, "")
	host := HostWithServices{
		Services: []Service{
			{Name: "virsh-running", Type: 7, Status: 0},
			{Name: "sshd", Type: 3, Status: 0},
		},
	}
	attachVirshOverview(&host)
	if host.Virsh != nil {
		t.Fatalf("expected no Virsh when disabled, got %+v", host.Virsh)
	}
	if len(host.ServiceGroups) == 0 {
		t.Fatal("expected service groups")
	}
	// virsh-running must remain in Program when feature is off
	found := false
	for _, g := range host.ServiceGroups {
		if g.Type != 7 {
			continue
		}
		for _, s := range g.Services {
			if s.Name == "virsh-running" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("virsh-running should stay in Program when overview is disabled")
	}
}
