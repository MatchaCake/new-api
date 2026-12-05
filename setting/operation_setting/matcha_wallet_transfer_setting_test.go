package operation_setting

import "testing"

func TestMatchaWalletTransferSettingDefaultsAndAllowList(t *testing.T) {
	d := MatchaWalletTransferSetting{Enabled: false, DailyLimit: 50, Destinations: "matcha-camera"}
	if got := GetMatchaWalletTransferSetting(); got != d {
		t.Fatalf("defaults changed: %+v", got)
	}
	if d.Active() {
		t.Fatal("must be off by default")
	}
	on := MatchaWalletTransferSetting{Enabled: true, DailyLimit: 50, Destinations: " matcha-camera , elsewhere"}
	if !on.Active() || !on.AllowsDestination("matcha-camera") {
		t.Fatal("matcha-camera must be allowed when listed")
	}
	// Only destinations the fork knows about can ever be allowed.
	for _, name := range []string{"elsewhere", "", "Matcha-Camera", "matcha-camera "} {
		if on.AllowsDestination(name) {
			t.Fatalf("%q must not be allowed", name)
		}
	}
	for _, bad := range []MatchaWalletTransferSetting{
		{Enabled: true, DailyLimit: 0, Destinations: "matcha-camera"},
		{Enabled: true, DailyLimit: 1001, Destinations: "matcha-camera"},
		{Enabled: true, DailyLimit: 50, Destinations: "elsewhere"},
		{Enabled: true, DailyLimit: 50, Destinations: ""},
	} {
		if bad.Active() {
			t.Fatalf("%+v must count as off", bad)
		}
	}
}
