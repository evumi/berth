package core

import "testing"

func TestDeploymentIsRelease(t *testing.T) {
	tests := []struct {
		trigger string
		want    bool
	}{
		// What someone chose to ship.
		{"manual", true},
		{"push", true},
		{"promote", true},
		{"webhook", true},
		{"rollback", true},
		// The platform re-running what is live.
		{"config", false},
		{"pr", false},
		{"wake", false},
		{"resume", false},
		{TriggerMigrate, false},
		{TriggerScale, false},
		// A trigger nobody listed is a release: it must be exempted on purpose.
		{"", true},
		{"something_new", true},
	}
	for _, tt := range tests {
		t.Run(tt.trigger, func(t *testing.T) {
			if got := (&Deployment{Trigger: tt.trigger}).IsRelease(); got != tt.want {
				t.Fatalf("IsRelease(%q) = %v, want %v", tt.trigger, got, tt.want)
			}
		})
	}
}

func TestDeploymentInProgress(t *testing.T) {
	all := []DeployStatus{DeployQueued, DeployDispatching, DeployWaitingRunner, DeployBuilding, DeployArtifactReady,
		DeployStarting, DeployHealthy, DeploySwitching, DeployLive, DeployFailed, DeployRolledBack, DeploySuperseded, DeployCancelled}
	for _, st := range all {
		for _, held := range []bool{false, true} {
			want := !st.Terminal() && !held
			if got := (&Deployment{Status: st, AwaitingApproval: held}).InProgress(); got != want {
				t.Errorf("status %s held %v: InProgress = %v, want %v", st, held, got, want)
			}
		}
	}
	// Spot checks that do not lean on Terminal.
	for _, tt := range []struct {
		name string
		d    Deployment
		want bool
	}{
		{"queued", Deployment{Status: DeployQueued}, true},
		{"building", Deployment{Status: DeployBuilding}, true},
		{"queued but held for approval", Deployment{Status: DeployQueued, AwaitingApproval: true}, false},
		{"live", Deployment{Status: DeployLive}, false},
		{"cancelled", Deployment{Status: DeployCancelled}, false},
	} {
		if got := tt.d.InProgress(); got != tt.want {
			t.Errorf("%s: InProgress = %v, want %v", tt.name, got, tt.want)
		}
	}
}
