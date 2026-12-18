package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustCfg(t *testing.T, js string) timedRingCfg {
	t.Helper()
	var c timedRingCfg
	if err := json.Unmarshal([]byte(js), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestValidateTimedRing_OK(t *testing.T) {
	c := mustCfg(t, `{"trigger":"vcc_main","frames":[
	 {"days":[1,2,3,4,5],"from":"08:00","to":"17:30","stages":[{"exts":["1201","1202"],"seconds":20},{"exts":["1203","1204"]}]},
	 {"stages":[{"exts":["1203","1204"],"seconds":25}]}]}`)
	if err := validateTimedRing(&c); err != nil {
		t.Fatal(err)
	}
	if c.Timezone != "Asia/Ho_Chi_Minh" {
		t.Errorf("tz default, got %q", c.Timezone)
	}
	if c.Frames[0].Stages[1].Seconds != 20 {
		t.Errorf("seconds default 20, got %d", c.Frames[0].Stages[1].Seconds)
	}
}

func TestValidateTimedRing_Rejects(t *testing.T) {
	bad := map[string]string{
		"no frames":     `{"frames":[]}`,
		"no stages":     `{"frames":[{"stages":[]}]}`,
		"bad ext":       `{"frames":[{"stages":[{"exts":["12'01"],"seconds":20}]}]}`,
		"lua injection": `{"frames":[{"stages":[{"exts":["1201');os.execute('x"],"seconds":20}]}]}`,
		"bad secs":      `{"frames":[{"stages":[{"exts":["1201"],"seconds":3}]}]}`,
		"only from":     `{"frames":[{"from":"08:00","stages":[{"exts":["1201"]}]}]}`,
		"from==to":      `{"frames":[{"from":"08:00","to":"08:00","stages":[{"exts":["1201"]}]}]}`,
		"bad time":      `{"frames":[{"from":"8:00","to":"17:00","stages":[{"exts":["1201"]}]}]}`,
		"bad day":       `{"frames":[{"days":[0],"stages":[{"exts":["1201"]}]}]}`,
		"dup day":       `{"frames":[{"days":[1,1],"stages":[{"exts":["1201"]}]}]}`,
		"bad tz":        `{"timezone":"x');os.execute('y","frames":[{"stages":[{"exts":["1201"]}]}]}`,
		"unknown tz":    `{"timezone":"Mars/Base","frames":[{"stages":[{"exts":["1201"]}]}]}`,
	}
	for name, js := range bad {
		c := mustCfg(t, js)
		if err := validateTimedRing(&c); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestLuaForTimedRing(t *testing.T) {
	c := mustCfg(t, `{"frames":[
	 {"days":[1,2,3,4,5],"from":"08:00","to":"17:30","stages":[{"exts":["1201","1202"],"seconds":20},{"exts":["1203","1204"],"seconds":30}]},
	 {"from":"22:00","to":"06:00","stages":[{"exts":["1205"],"seconds":15}]}]}`)
	if err := validateTimedRing(&c); err != nil {
		t.Fatal(err)
	}
	l := luaForTimedRing(&c)
	if strings.ContainsAny(l, "\n\r") {
		t.Error("lua must be a single line")
	}
	if !strings.HasPrefix(l, "~") {
		t.Error("inline lua must start with ~")
	}
	for _, want := range []string{
		"from=480,to=1050,days={[1]=true,[2]=true,[3]=true,[4]=true,[5]=true,}",
		"{secs=20,exts={'1201','1202',}}", "{secs=30,exts={'1203','1204',}}",
		"from=1320,to=360", "strftime_tz Asia/Ho_Chi_Minh %u %H %M", "miphone::wake", "continue_on_fail", "show channels like", "skip busy",
	} {
		if !strings.Contains(l, want) {
			t.Errorf("lua missing %q", want)
		}
	}
	if strings.Contains(l, "${") || strings.Contains(l, "$1") {
		t.Error("lua must not contain FS variable/capture syntax")
	}
}

func TestTimedRingTrigger(t *testing.T) {
	if _, err := templateTrigger("timed_ring", json.RawMessage(`{"trigger":"vcc main"}`)); err == nil {
		t.Error("expected slug refusal")
	}
	trig, err := templateTrigger("timed_ring", json.RawMessage(`{"trigger":"vcc_main"}`))
	if err != nil || trig != "^vcc_main$" {
		t.Errorf("trigger = %q err=%v", trig, err)
	}
}

func TestNeedsApply(t *testing.T) {
	for _, a := range []string{"template.create", "template.delete", "ext.create", "ext.reset_password", "did.assign_inbound"} {
		if !needsApply(a) {
			t.Errorf("%s should trigger apply", a)
		}
	}
	for _, a := range []string{"trunk.create", "recording.delete", "user.create"} {
		if needsApply(a) {
			t.Errorf("%s should not trigger apply", a)
		}
	}
}
