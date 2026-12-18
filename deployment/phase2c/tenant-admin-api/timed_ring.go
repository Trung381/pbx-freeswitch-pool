package main

// timed_ring template: ring groups in stages, chosen by time frame.
//
//   {
//     "trigger":  "vcc_main",
//     "timezone": "Asia/Ho_Chi_Minh",
//     "frames": [
//       {"name":"Gio hanh chinh", "days":[1,2,3,4,5], "from":"08:00", "to":"17:30",
//        "stages":[{"exts":["1201","1202"],"seconds":20},{"exts":["1203","1204"],"seconds":20}]},
//       {"name":"Con lai", "stages":[{"exts":["1203","1204"],"seconds":20},{"exts":["1201","1202"],"seconds":20}]}
//     ],
//     "fallback": {"kind":"voicemail","val":"1201"}
//   }
//
// The first frame whose day + time window matches "now" (in the timezone) is used; a frame with no
// from/to matches the whole day, so put it last as the catch-all. Inside a frame the stages ring in
// order: every ext of a stage rings together; if nobody answers within `seconds`, the next stage rings.
//
// The generated action is a FreeSWITCH inline Lua script. It also wakes sleeping phones (APNs/FCM) for
// the stage that is about to ring, through the miphone::wake event handled by miphone-pushgw, so a phone
// whose app is in the background still rings. The script is a single line on purpose: it is stored in an
// XML attribute and newlines there collapse to spaces. Only validated tokens (digits, ext names, a
// timezone name) are ever interpolated into it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

type timedRingStage struct {
	Exts    []string `json:"exts"`
	Seconds int      `json:"seconds"`
}

type timedRingFrame struct {
	Name   string           `json:"name"`
	Days   []int            `json:"days"` // ISO weekday, 1=Mon .. 7=Sun; empty = every day
	From   string           `json:"from"` // "HH:MM"; empty with empty To = whole day
	To     string           `json:"to"`   // "HH:MM" or "24:00"
	Stages []timedRingStage `json:"stages"`
}

type timedRingCfg struct {
	Trigger  string           `json:"trigger"`
	Timezone string           `json:"timezone"`
	Frames   []timedRingFrame `json:"frames"`
	Fallback dest             `json:"fallback"`
}

var (
	hhmmRE = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)
	tzRE   = regexp.MustCompile(`^[A-Za-z0-9_+\-]+(/[A-Za-z0-9_+\-]+){0,2}$`)
)

func parseHHMM(s string, allow24 bool) (int, error) {
	if allow24 && s == "24:00" {
		return 1440, nil
	}
	m := hhmmRE.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("bad time %q (want HH:MM)", s)
	}
	var h, mi int
	fmt.Sscanf(m[1], "%d", &h)
	fmt.Sscanf(m[2], "%d", &mi)
	return h*60 + mi, nil
}

// validateTimedRing checks structure only (no DB). It normalises Timezone and Seconds in place.
func validateTimedRing(c *timedRingCfg) error {
	if c.Timezone == "" {
		c.Timezone = "Asia/Ho_Chi_Minh"
	}
	if !tzRE.MatchString(c.Timezone) {
		return errors.New("timezone invalid")
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return errors.New("timezone unknown: " + c.Timezone)
	}
	if len(c.Frames) == 0 || len(c.Frames) > 8 {
		return errors.New("timed_ring: 1..8 frames required")
	}
	for fi := range c.Frames {
		f := &c.Frames[fi]
		if len(f.Stages) == 0 || len(f.Stages) > 10 {
			return fmt.Errorf("frame %d: 1..10 stages required", fi+1)
		}
		seen := map[int]bool{}
		for _, d := range f.Days {
			if d < 1 || d > 7 || seen[d] {
				return fmt.Errorf("frame %d: days must be unique values 1..7 (1=Mon)", fi+1)
			}
			seen[d] = true
		}
		if (f.From == "") != (f.To == "") {
			return fmt.Errorf("frame %d: set both from and to, or neither", fi+1)
		}
		if f.From != "" {
			a, err := parseHHMM(f.From, false)
			if err != nil {
				return fmt.Errorf("frame %d: %v", fi+1, err)
			}
			b, err := parseHHMM(f.To, true)
			if err != nil {
				return fmt.Errorf("frame %d: %v", fi+1, err)
			}
			if a == b {
				return fmt.Errorf("frame %d: from and to must differ", fi+1)
			}
		}
		for si := range f.Stages {
			st := &f.Stages[si]
			if len(st.Exts) == 0 || len(st.Exts) > 10 {
				return fmt.Errorf("frame %d stage %d: 1..10 exts required", fi+1, si+1)
			}
			for _, e := range st.Exts {
				if !destExtRE.MatchString(e) {
					return fmt.Errorf("frame %d stage %d: ext %q invalid", fi+1, si+1, e)
				}
			}
			if st.Seconds == 0 {
				st.Seconds = 20
			}
			if st.Seconds < 5 || st.Seconds > 120 {
				return fmt.Errorf("frame %d stage %d: seconds must be 5..120", fi+1, si+1)
			}
		}
	}
	return nil
}

// luaForTimedRing renders the single-line Lua. cfg must have passed validateTimedRing.
func luaForTimedRing(c *timedRingCfg) string {
	var b strings.Builder
	b.WriteString("~local s = session local api = freeswitch.API() ")
	b.WriteString("local hb = tonumber(freeswitch.getGlobalVariable('miphone_gw_hb') or '0') or 0 ")
	b.WriteString("local dom = s:getVariable('domain_name') ")
	fmt.Fprintf(&b, "local frames = {")
	for _, f := range c.Frames {
		from, to := 0, 1440
		if f.From != "" {
			from, _ = parseHHMM(f.From, false)
			to, _ = parseHHMM(f.To, true)
		}
		days := f.Days
		if len(days) == 0 {
			days = []int{1, 2, 3, 4, 5, 6, 7}
		}
		fmt.Fprintf(&b, "{from=%d,to=%d,days={", from, to)
		for _, d := range days {
			fmt.Fprintf(&b, "[%d]=true,", d)
		}
		b.WriteString("},stages={")
		for _, st := range f.Stages {
			b.WriteString("{secs=")
			fmt.Fprintf(&b, "%d,exts={", st.Seconds)
			for _, e := range st.Exts {
				fmt.Fprintf(&b, "'%s',", e)
			}
			b.WriteString("}},")
		}
		b.WriteString("}},")
	}
	b.WriteString("} ")
	// pick the frame for "now" in the configured timezone
	fmt.Fprintf(&b, "local now = api:executeString('strftime_tz %s %%u %%H %%M') or '' ", c.Timezone)
	b.WriteString("local dw, hh, mm = now:match('(%d+)%s+(%d+)%s+(%d+)') ")
	b.WriteString("dw = tonumber(dw) or 1 hh = tonumber(hh) or 0 mm = tonumber(mm) or 0 local t = hh * 60 + mm ")
	b.WriteString("local prev = (dw == 1) and 7 or (dw - 1) local chosen = nil local ci = 0 ")
	b.WriteString("for i, f in ipairs(frames) do local ok = false ")
	b.WriteString("if f.from < f.to then ok = (f.days[dw] == true) and t >= f.from and t < f.to ")
	b.WriteString("else ok = ((f.days[dw] == true) and t >= f.from) or ((f.days[prev] == true) and t < f.to) end ")
	b.WriteString("if ok then chosen = f ci = i break end end ")
	// ringback + wake helper
	b.WriteString("s:setVariable('ringback', '%(1000,3000,425)') s:setVariable('transfer_ringback', '%(1000,3000,425)') ")
	b.WriteString("s:setVariable('hangup_after_bridge', 'true') s:setVariable('continue_on_fail', 'true') ")
	b.WriteString("local function wake(exts, tag) if os.time() - hb >= 30 then return end ")
	b.WriteString("for _, x in ipairs(exts) do local e = freeswitch.Event('CUSTOM', 'miphone::wake') ")
	b.WriteString("e:addHeader('wake-uuid', s:get_uuid()) e:addHeader('wake-user', x) e:addHeader('wake-domain', dom) ")
	b.WriteString("e:addHeader('wake-var', 'miphone_ready_' .. tag .. '_' .. x) ")
	b.WriteString("e:addHeader('wake-caller', s:getVariable('caller_id_number') or '') e:addHeader('wake-name', s:getVariable('caller_id_name') or '') e:fire() end ")
	b.WriteString("local t0 = os.time() local firstReg = nil ")
	b.WriteString("while s:ready() and os.time() - t0 < 10 do local n = 0 local reg = 0 ")
	b.WriteString("for _, x in ipairs(exts) do local v = s:getVariable('miphone_ready_' .. tag .. '_' .. x) ")
	b.WriteString("if v ~= nil then n = n + 1 if v == 'registered' then reg = reg + 1 end end end ")
	b.WriteString("if reg > 0 and firstReg == nil then firstReg = os.time() end ")
	b.WriteString("if n == #exts then break end ")
	b.WriteString("if firstReg ~= nil and os.time() - firstReg >= 3 then break end ")
	b.WriteString("freeswitch.msleep(100) end end ")
	// run the stages
	b.WriteString("if chosen == nil then freeswitch.consoleLog('notice', 'timed-ring no frame matches now=' .. now .. '\\n') else ")
	b.WriteString("for si, st in ipairs(chosen.stages) do if not s:ready() then break end ")
	// skip exts that are already in a call or ringing for another call (no call waiting)
	b.WriteString("local free = {} for _, x in ipairs(st.exts) do ")
	b.WriteString("local o = api:executeString('show channels like ' .. x .. '@' .. dom) or '' ")
	b.WriteString("local n = tonumber(o:match('(%d+) total')) or 0 ")
	b.WriteString("if n == 0 then free[#free + 1] = x else freeswitch.consoleLog('notice', 'timed-ring skip busy ext=' .. x .. '\\n') end end ")
	b.WriteString("if #free > 0 then ")
	b.WriteString("wake(free, ci .. '_' .. si) if not s:ready() then break end ")
	b.WriteString("local legs = {} for _, x in ipairs(free) do legs[#legs + 1] = 'user/' .. x .. '@' .. dom end ")
	b.WriteString("s:setVariable('call_timeout', tostring(st.secs)) s:setVariable('originate_timeout', tostring(st.secs)) ")
	b.WriteString("freeswitch.consoleLog('notice', 'timed-ring frame=' .. ci .. ' stage=' .. si .. ' ring=' .. table.concat(free, ',') .. '\\n') ")
	b.WriteString("s:execute('bridge', table.concat(legs, ',')) ")
	b.WriteString("end ")
	b.WriteString("if s:getVariable('originate_disposition') == 'SUCCESS' then break end end end")
	return b.String()
}

func compileTimedRing(ctx context.Context, s *server, tenantID int, cfg json.RawMessage) ([]dialplanAction, error) {
	var c timedRingCfg
	if err := json.Unmarshal(cfg, &c); err != nil {
		return nil, err
	}
	if err := validateTimedRing(&c); err != nil {
		return nil, err
	}
	if s != nil {
		seen := map[string]bool{}
		for _, f := range c.Frames {
			for _, st := range f.Stages {
				for _, e := range st.Exts {
					if seen[e] {
						continue
					}
					seen[e] = true
					var n int
					_ = s.db.QueryRow(ctx, `
						SELECT count(*) FROM directory_domain_users du
						JOIN directory_domains d ON d.id = du.parent_id
						WHERE d.tenant_id = $1 AND du.name = $2`, tenantID, e).Scan(&n)
					if n == 0 {
						return nil, errors.New("timed_ring ext not in tenant: " + e)
					}
				}
			}
		}
	}
	actions := []dialplanAction{
		{"set", fmt.Sprintf("tenant_id=%d", tenantID)},
		{"set", "hangup_after_bridge=true"},
		{"lua", luaForTimedRing(&c)},
	}
	if c.Fallback.Kind != "" && s != nil {
		app, data, err := s.resolveDest(ctx, tenantID, c.Fallback)
		if err != nil {
			return nil, errors.New("timed_ring fallback: " + err.Error())
		}
		actions = append(actions, dialplanAction{app, data})
	}
	return actions, nil
}
