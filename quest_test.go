package main

import (
	"crypto/sha256"
	"encoding/json"
	"math"
	"testing"
	"time"
)

// questing seats n players with confirmed datagram paths and starts Wake the Warden.
func questing(t *testing.T, n int) (*room, []*client) {
	t.Helper()
	g := testRegistry()
	host, _ := g.create(t0)
	r := mustRoom(t, g, host.Room)
	tokens := []string{host.Token}
	for range n - 1 {
		a, _ := g.join(host.Room, "", t0)
		tokens = append(tokens, a.Token)
	}
	var clients []*client
	for _, tok := range tokens {
		c := newClient()
		if _, err := r.attach(tok, c, t0); err != nil {
			t.Fatal(err)
		}
		clients = append(clients, c)
	}
	start := action{T: "start", Mode: "quest", Map: "warden"}
	if r.act(clients[0], start, t0); r.phase != "lobby" {
		t.Fatal("quest started before every player confirmed datagrams")
	}
	for _, c := range clients {
		r.datagram(c, dgram(1, [3]float64{0, 0, 0}))
	}
	if r.act(clients[0], start, t0); r.phase != "playing" || r.quest == nil {
		t.Fatal("host could not start the quest")
	}
	return r, clients
}

// hold sends one input per tick for the given number of ticks, or until done reports true.
func hold(r *room, c *client, keys, yaw float64, ticks int, done func(*player) bool) {
	p := r.seatOf(c)
	for range ticks {
		r.datagram(c, dgram(p.recvSeq+1, [3]float64{keys, yaw, 0}))
		r.step(t0)
		if done != nil && done(p) {
			return
		}
	}
}

func place(p *player, x, y, z float64) {
	p.x, p.y, p.z, p.vy, p.air = x, y, z, 0, 0
	p.safe = vec{x, y, z}
	p.record() // shots start from the recorded position
}

func grounded(p *player) bool { return p.air == 0 && p.vy == 0 }

// hopTo jumps toward (x, z), stops steering once over it and waits for the landing.
func hopTo(r *room, c *client, x, z float64) {
	p := r.seatOf(c)
	yaw := math.Atan2(x-p.x, z-p.z)
	hold(r, c, 1|jumpKey, yaw, 1, nil)
	hold(r, c, 1, yaw, 30, func(p *player) bool { return math.Hypot(x-p.x, z-p.z) < 20 })
	hold(r, c, 0, yaw, 60, grounded)
}

func TestQuestStartsSoloOrSquadAndChecksModeAndMap(t *testing.T) {
	r, cs := questing(t, 1)
	p := r.players[0]
	if p.x != -120 || p.z != 0 || p.y != 0 || p.hp != 100 || p.yaw != 0 || !p.contender {
		t.Fatalf("solo spawn %+v, want the trailhead facing down the trail", vec{p.x, p.y, p.z})
	}
	if r.quest.maxHP != wardenHP || r.quest.open() {
		t.Fatalf("solo Warden %.0f HP open=%v", r.quest.maxHP, r.quest.open())
	}

	squad, scs := questing(t, 3)
	for i, p := range squad.players[:3] {
		if p.z != 0 || p.x != float64(i-2)*60 || p.hp != 100 {
			t.Fatalf("seat %d spawned at (%f, %f)", i, p.x, p.z)
		}
	}
	if squad.quest.maxHP != 3*wardenHP {
		t.Fatalf("three contenders face %.0f HP, want %.0f", squad.quest.maxHP, 3*wardenHP)
	}

	r.phase, r.checkpoint = "results", "clearing"
	for _, bad := range []action{{Mode: "quest", Map: "forest"}, {Mode: "survival", Map: "warden"}, {Mode: "range", Map: "warden"}} {
		bad.T = "start"
		messages(cs[0], "")
		if r.act(cs[0], bad, t0); r.phase != "results" {
			t.Fatalf("%s/%s started", bad.Mode, bad.Map)
		}
		if rej := messages(cs[0], "reject"); len(rej) != 1 || rej[0]["why"] != "mode" {
			t.Fatalf("%s/%s: %v", bad.Mode, bad.Map, rej)
		}
	}
	if r.act(cs[0], action{T: "start", Mode: "range", Map: "orbital"}, t0); r.quest != nil || r.checkpoint != "" {
		t.Fatal("switching to the range kept the quest checkpoint")
	}
	if squad.datagram(scs[1], dgram(2, [3]float64{63, 0, 0})); squad.players[1].recvSeq != 2 {
		t.Fatal("the quest refused the jump key")
	}
}

func TestQuestRavineNeedsAJumpAndAMissReturnsToTheLastFoothold(t *testing.T) {
	r, cs := questing(t, 1)
	p := r.players[0]
	messages(cs[0], "")
	// Walking straight off the trailhead drops into the ravine.
	hold(r, cs[0], 1, 0, 200, func(p *player) bool { return p.z > 420 })
	if p.z > 440 || r.quest.ground(p.x, p.z, p.y) != math.Inf(-1) {
		t.Fatalf("walked over the ravine at z=%.0f", p.z)
	}
	fallen := 0
	hold(r, cs[0], 0, 0, 60, func(p *player) bool { fallen++; return p.y == 0 && grounded(p) })
	got := messages(cs[0], "recover")
	if len(got) != 1 || p.hp != 100 || r.phase != "playing" || p.z > 400-safeInset || p.y != 0 {
		t.Fatalf("missed jump: %d recover messages, hp %.0f, at (%.0f, %.0f, %.0f)", len(got), p.hp, p.x, p.y, p.z)
	}
	if got[0]["z"] != p.z || got[0]["seat"] != 0.0 {
		t.Fatalf("recover message %v does not name the foothold", got[0])
	}

	// Run up and jump: the plateau is comfortably in reach.
	hold(r, cs[0], 1, 0, 60, func(p *player) bool { return p.z > 300 })
	hold(r, cs[0], 1|jumpKey, 0, 1, nil)
	hold(r, cs[0], 1, 0, 60, grounded)
	if p.y != 0 || p.z < 640 || len(messages(cs[0], "recover")) != 0 {
		t.Fatalf("jump landed at (%.0f, %.0f)", p.y, p.z)
	}
}

func TestQuestTrunkAndRailingBlockWalkingButJumpOrVaultClearsThem(t *testing.T) {
	r, cs := questing(t, 1)
	p := r.players[0]
	place(p, 0, 0, 700)
	hold(r, cs[0], 1, 0, 30, nil)
	if p.z > 860-playerRadius || !vaultable(p.x, p.z, p.y) {
		t.Fatalf("walked into the trunk: z=%.1f", p.z)
	}
	hold(r, cs[0], 1|jumpKey, 0, 1, nil)
	if p.vy != vaultV-gravityStep {
		t.Fatalf("Space at the trunk gave vy %.1f, want the vault boost", p.vy)
	}
	hold(r, cs[0], 1, 0, 60, func(p *player) bool { return p.z > 920+playerRadius && grounded(p) })
	if p.z <= 920+playerRadius || p.y != 0 {
		t.Fatalf("vault ended at (%.0f, %.0f)", p.y, p.z)
	}

	west := -math.Pi / 2
	place(p, -300, 0, 1250)
	hold(r, cs[0], 1, west, 30, nil)
	if p.x <= -450+playerRadius {
		t.Fatalf("walked through the railing: x=%.1f", p.x)
	}
	// A plain jump from a step back also clears it, landing on the raised Alpha ledge.
	place(p, -300, 0, 1250)
	hold(r, cs[0], 1|jumpKey, west, 1, nil)
	if p.vy != jumpV-gravityStep {
		t.Fatalf("jump away from obstacles gave vy %.1f", p.vy)
	}
	hold(r, cs[0], 1, west, 60, func(p *player) bool { return p.x < -540 })
	hold(r, cs[0], 0, west, 60, grounded)
	if p.y != 30 || p.x > -540 {
		t.Fatalf("railing jump ended at (%.0f, %.0f), want the Alpha ledge", p.x, p.y)
	}
}

func TestQuestHardRouteReachesTheBonusGear(t *testing.T) {
	r, cs := questing(t, 1)
	p := r.players[0]
	place(p, 260, 0, 190)
	messages(cs[0], "")
	for _, s := range []struct{ x, z, top float64 }{{440, 190, 55}, {600, 340, 105}, {630, 530, 105}} {
		hopTo(r, cs[0], s.x, s.z)
		if p.y != s.top || !grounded(p) {
			t.Fatalf("hop to (%.0f, %.0f) ended at y=%.1f (%.0f, %.0f)", s.x, s.z, p.y, p.x, p.z)
		}
	}
	if len(messages(cs[0], "recover")) != 0 || p.safe.y != perch.top {
		t.Fatal("the hard route should not need a recovery")
	}
	r.act(cs[0], action{T: "pickup", Station: "kilnwheel", Slot: 1}, t0)
	if p.slots[1] != "kilnwheel" {
		t.Fatalf("bonus pickup refused: %v", messages(cs[0], "reject"))
	}

	// From the ravine floor below the perch, the gear is out of reach.
	other, ocs := questing(t, 1)
	place(other.players[0], 630, 0, 700)
	messages(ocs[0], "")
	other.act(ocs[0], action{T: "pickup", Station: "kilnwheel", Slot: 1}, t0)
	if rej := messages(ocs[0], "reject"); len(rej) != 1 || rej[0]["why"] != "reach" {
		t.Fatalf("pickup from below the perch: %v", rej)
	}
}

func TestQuestHasNoFriendlyFire(t *testing.T) {
	r, cs := questing(t, 2)
	a, b := r.players[0], r.players[1]
	place(a, 0, 0, 100)
	place(b, 160, 0, 100)
	r.tick += 30
	shot, why := fire(r, cs[0], action{ID: 1, Tick: float64(r.tick), Seq: a.ackSeq, W: "handgun", D: [3]float64{1, 0, 0}})
	if why != "" || shot["hitBoss"] != false || b.hp != 100 {
		t.Fatalf("shot through a squadmate: %v %q hp %.0f", shot, why, b.hp)
	}
}

func TestQuestRelaysOpenTheGateAndSaveTheClearingCheckpoint(t *testing.T) {
	r, cs := questing(t, 2)
	p := r.players[0]
	place(p, 0, 0, 1400)
	hold(r, cs[0], 1, 0, 30, nil)
	if p.z >= gate.z0-playerRadius {
		t.Fatalf("walked through the closed gate: z=%.0f", p.z)
	}
	messages(cs[0], "")
	r.act(cs[0], action{T: "interact"}, t0)
	if rej := messages(cs[0], "reject"); len(rej) != 1 || rej[0]["why"] != "reach" || r.quest.relays[0] {
		t.Fatalf("relay activated out of reach: %v", rej)
	}
	place(p, -650, 0, 1250) // under the Alpha ledge, not on it
	if r.act(cs[0], action{T: "interact"}, t0); r.quest.relays[0] {
		t.Fatal("Alpha activated from below its ledge")
	}

	place(p, -600, 30, 1200)
	r.act(cs[0], action{T: "interact"}, t0)
	got := messages(cs[1], "quest")
	if !r.quest.relays[0] || len(got) != 1 || got[0]["relay"] != 0.0 || got[0]["by"] != 0.0 || r.checkpoint != "" {
		t.Fatalf("Alpha activation broadcast %v checkpoint %q", got, r.checkpoint)
	}
	place(r.players[1], 700, 0, 1300)
	messages(cs[0], "")
	r.act(cs[1], action{T: "interact"}, t0)
	got = messages(cs[0], "quest")
	if !r.quest.open() || r.checkpoint != "clearing" || len(got) != 1 || got[0]["saved"] != true ||
		got[0]["checkpoint"] != "clearing" || got[0]["q"].([]any)[1] != 1.0 {
		t.Fatalf("both relays: open=%v checkpoint %q, broadcast %v", r.quest.open(), r.checkpoint, got)
	}
	hold(r, cs[0], 0, 0, 1, nil)
	place(p, 0, 0, 1400)
	hold(r, cs[0], 1, 0, 30, nil)
	if p.z < 1600 || p.y != 0 {
		t.Fatalf("the open gate still blocks the clearing: z=%.0f", p.z)
	}
}

func aimAtCore(p *player) [3]float64 {
	d := vec{wardenX - p.x, floorY + wardenCore - p.y, wardenZ - p.z}.unit()
	return [3]float64{d.x, d.y, d.z}
}

func TestWardenTelegraphsItsStrikeAndCoverBlocksShotsAndStrikes(t *testing.T) {
	r, cs := questing(t, 2)
	q := r.quest
	hidden, open := r.players[0], r.players[1]
	// Behind the inner west pillar, on the line from the Warden through it.
	dx, dz := -200-wardenX, 2150-wardenZ
	k := 220 / math.Hypot(dx, dz)
	place(hidden, -200+dx*k, 0, 2150+dz*k)
	place(open, 0, 0, 1700)
	if exposed(hidden) || !exposed(open) {
		t.Fatal("cover geometry: the hidden spot is exposed or the open spot is covered")
	}

	shoot := func(c *client, p *player, id int) map[string]any {
		r.tick += 30 // past any rate limit
		shot, why := fire(r, c, action{ID: id, Tick: float64(r.tick), Seq: p.ackSeq, W: "handgun", D: aimAtCore(p)})
		if why != "" {
			t.Fatalf("shot %d refused: %s", id, why)
		}
		return shot
	}
	if shot := shoot(cs[1], open, 1); shot["hitBoss"] != true || q.hp != q.maxHP {
		t.Fatalf("the sleeping Warden took damage: %v, hp %.0f", shot, q.hp)
	}
	r.quest.relays = [2]bool{true, true}
	if shot := shoot(cs[0], hidden, 2); shot["hitBoss"] != false || q.hp != q.maxHP {
		t.Fatalf("a shot passed through cover: %v", shot)
	}
	if shoot(cs[1], open, 3); q.hp != q.maxHP-34 || open.score != 34 {
		t.Fatalf("an open shot should deal 34, Warden hp %.0f", q.hp)
	}

	q.state, q.timer = wardenIdle, 1
	var states []int
	for range wardenTicks[wardenWindup] + wardenTicks[wardenStrike] + 2 {
		r.step(t0)
		if len(states) == 0 || states[len(states)-1] != q.state {
			states = append(states, q.state)
		}
		if q.state == wardenWindup && (open.hp != 100 || hidden.hp != 100) {
			t.Fatal("the wind-up must only telegraph")
		}
	}
	if len(states) != 3 || states[0] != wardenWindup || states[1] != wardenStrike || states[2] != wardenRecover {
		t.Fatalf("state order %v, want windup, strike, recover", states)
	}
	if hidden.hp != 100 || open.hp != 100-strikeDamage {
		t.Fatalf("after one strike: covered %.0f HP, exposed %.0f HP", hidden.hp, open.hp)
	}
}

func TestQuestSquadWipeKeepsTheCheckpointForAHostRetry(t *testing.T) {
	r, cs := questing(t, 2)
	// Without a saved checkpoint, asking for one restarts the quest from the trailhead.
	r.phase = "results"
	r.act(cs[0], action{T: "start", Mode: "quest", Map: "warden", Checkpoint: true}, t0)
	if r.quest.open() || r.players[0].z != 0 {
		t.Fatal("an unsaved checkpoint was honoured")
	}

	place(r.players[0], -600, 30, 1200)
	r.act(cs[0], action{T: "interact"}, t0)
	place(r.players[1], 700, 0, 1300)
	r.act(cs[1], action{T: "interact"}, t0)
	r.quest.hp -= 500
	r.players[0].mags["handgun"] = 2
	for _, p := range r.players[:2] {
		p.hp = 0
	}
	messages(cs[0], "")
	for range 50 {
		r.step(t0)
	}
	res := messages(cs[0], "results")
	if r.phase != "results" || len(res) != 1 || r.checkpoint != "clearing" {
		t.Fatalf("wipe: phase %s checkpoint %q results %v", r.phase, r.checkpoint, res)
	}
	quest := res[0]["quest"].(map[string]any)
	if quest["outcome"] != "wipe" || quest["checkpoint"] != "clearing" || len(res[0]["players"].([]any)) != 2 {
		t.Fatalf("wipe results %v", res[0])
	}

	messages(cs[1], "")
	r.act(cs[1], action{T: "start", Mode: "quest", Map: "warden", Checkpoint: true}, t0)
	if r.phase != "results" {
		t.Fatal("a guest started the retry")
	}
	r.act(cs[0], action{T: "start", Mode: "quest", Map: "warden", Checkpoint: true}, t0)
	q := r.quest
	if r.phase != "playing" || !q.open() || q.hp != q.maxHP || q.maxHP != 2*wardenHP || r.checkpoint != "clearing" {
		t.Fatalf("retry: open=%v hp %.0f/%.0f checkpoint %q", q.open(), q.hp, q.maxHP, r.checkpoint)
	}
	for _, p := range r.players[:2] {
		if p.z != 1650 || p.hp != 100 || p.mags["handgun"] != 12 || p.safe.z != 1650 {
			t.Fatalf("seat %d retried at z=%.0f with %.0f HP", p.seat, p.z, p.hp)
		}
	}
	run := messages(cs[1], "run")
	if len(run) != 1 || run[0]["quest"].(map[string]any)["q"].([]any)[0] != 3.0 {
		t.Fatalf("retry run message %v", run)
	}

	r.phase = "results"
	r.act(cs[0], action{T: "start", Mode: "quest", Map: "warden"}, t0)
	if r.quest.open() || r.checkpoint != "" || r.players[0].z != 0 {
		t.Fatal("RESTART QUEST should start fresh from the trailhead")
	}
}

func TestWardenDefeatCompletesTheQuestForTheWholeSquad(t *testing.T) {
	r, cs := questing(t, 2)
	shooter, fallen := r.players[0], r.players[1]
	r.quest.relays = [2]bool{true, true}
	r.checkpoint = "clearing"
	fallen.hp = 0
	place(shooter, 0, 0, 1700)
	r.quest.hp = 20
	r.tick += 30
	if _, why := fire(r, cs[0], action{ID: 1, Tick: float64(r.tick), Seq: shooter.ackSeq, W: "handgun", D: aimAtCore(shooter)}); why != "" {
		t.Fatal(why)
	}
	if r.quest.outcome != "victory" || r.checkpoint != "" || shooter.kills != 1 {
		t.Fatalf("outcome %q checkpoint %q", r.quest.outcome, r.checkpoint)
	}
	r.act(cs[1], action{T: "interact"}, t0) // the spectator cannot act
	for range 50 {
		r.step(t0)
	}
	for i, c := range cs {
		res := messages(c, "results")
		if len(res) != 1 || res[0]["quest"].(map[string]any)["outcome"] != "victory" || len(res[0]["players"].([]any)) != 2 {
			t.Fatalf("client %d results %v", i, res)
		}
	}
}

func TestQuestSnapshotCarriesBodiesAndSharedState(t *testing.T) {
	r, cs := questing(t, 5)
	r.step(t0)
	var snap struct {
		V [][5]float64 `json:"v"`
		Q [8]float64   `json:"q"`
		S [3]float64   `json:"s"`
	}
	msg := <-cs[0].datagram
	for len(cs[0].datagram) > 0 {
		msg = <-cs[0].datagram
	}
	if err := json.Unmarshal(msg, &snap); err != nil || len(snap.V) != 5 || len(msg) > 1100 {
		t.Fatalf("quest snapshot (%d bytes): %s", len(msg), msg)
	}
	if snap.Q[2] != wardenX || snap.Q[3] != wardenZ || snap.Q[5] != 5*wardenHP || snap.S[2] != 0 {
		t.Fatalf("snapshot state %v safe %v", snap.Q, snap.S)
	}
}

func TestQuestClosedGateBlocksBothFlanksOfTheClearing(t *testing.T) {
	r, cs := questing(t, 1)
	p := r.players[0]
	// From the outer corner of each relay ledge, jump around the end of the gate into the clearing.
	for _, from := range []vec{{912, 0, 1408}, {-830, 30, 1408}} {
		side := math.Copysign(1, from.x)
		place(p, from.x, from.y, from.z)
		hold(r, cs[0], 1|jumpKey, math.Atan2(side*990-p.x, 1480-p.z), 1, nil)
		hold(r, cs[0], 1, math.Atan2(side*990-p.x, 1480-p.z), 30, func(p *player) bool { return math.Abs(p.x) >= 985 })
		hold(r, cs[0], 1, math.Atan2(side*912-p.x, 1584-p.z), 60, grounded)
		if p.z >= gate.z0 {
			t.Fatalf("side %.0f: reached the clearing around the closed gate at (%.0f, %.0f)", side, p.x, p.z)
		}
	}
}

func TestQuestBroadcastsAreStampedWithTheServerTick(t *testing.T) {
	r, cs := questing(t, 1)
	run := messages(cs[0], "run")
	if len(run) != 1 || run[0]["quest"].(map[string]any)["tick"] != float64(r.tick) {
		t.Fatalf("run quest state is not tick stamped: %v", run)
	}
	r.tick += 7
	place(r.players[0], -600, 30, 1200)
	r.act(cs[0], action{T: "interact"}, t0)
	if got := messages(cs[0], "quest"); len(got) != 1 || got[0]["tick"] != float64(r.tick) {
		t.Fatalf("relay broadcast %v, want tick %d", got, r.tick)
	}
}

func TestQuestWipesWhenNoOnlineContenderIsAlive(t *testing.T) {
	r, cs := questing(t, 2)
	r.checkpoint = "clearing"
	r.quest.relays = [2]bool{true, true}
	r.players[1].hp = 0
	r.detach(cs[0], false, t0) // the last survivor drops while alive
	r.step(t0)
	if r.quest.outcome != "wipe" {
		t.Fatal("a disconnected survivor stalled the wipe")
	}
	if p := r.players[0]; p == nil || p.tokenHash == ([32]byte{}) || p.hp <= 0 {
		t.Fatal("the disconnected seat must stay reconnectable through the grace period")
	}
	for range 50 {
		r.step(t0)
	}
	if r.phase != "results" || r.host != 1 {
		t.Fatalf("phase %s host %d after the wipe", r.phase, r.host)
	}
	r.act(cs[1], action{T: "start", Mode: "quest", Map: "warden", Checkpoint: true}, t0)
	if r.phase != "playing" || !r.quest.open() || r.players[1].z != 1650 {
		t.Fatal("the online squadmate could not retry from the checkpoint")
	}

	// A solo player dropping briefly is not a wipe.
	solo, scs := questing(t, 1)
	solo.detach(scs[0], false, t0)
	solo.step(t0)
	if solo.quest.outcome != "" {
		t.Fatal("a solo reconnect window wiped the quest")
	}
}

func TestFutureShotDoesNotFinishTheReload(t *testing.T) {
	r, cs := questing(t, 1)
	p := r.players[0]
	r.tick += 30
	p.mags["handgun"] = 0
	messages(cs[0], "")
	r.act(cs[0], action{T: "reload", Tick: float64(r.tick + 100)}, t0)
	// A refused reload tells the client its true magazine so it cannot refill locally.
	if rej := messages(cs[0], "reject"); len(rej) != 1 || rej[0]["why"] != "tick" || rej[0]["w"] != "handgun" || rej[0]["mag"] != 0.0 {
		t.Fatalf("refused reload: %v", rej)
	}
	r.act(cs[0], action{T: "reload", Tick: float64(r.tick)}, t0)
	if p.reloading != "handgun" {
		t.Fatal("reload did not start")
	}
	if _, why := fire(r, cs[0], action{ID: 1, Tick: float64(r.tick + 100), Seq: p.ackSeq, W: "handgun", D: [3]float64{0, 0, 1}}); why != "tick" {
		t.Fatalf("future shot: %q", why)
	}
	if p.reloading != "handgun" || p.mags["handgun"] != 0 {
		t.Fatalf("a future-dated shot finished the reload: reloading %q mag %d", p.reloading, p.mags["handgun"])
	}
}

func TestQuestBonusPickupNeedsToStandOnThePerch(t *testing.T) {
	r, cs := questing(t, 1)
	p := r.players[0]
	pick := func() string {
		messages(cs[0], "")
		r.act(cs[0], action{T: "pickup", Station: "kilnwheel", Slot: 1}, t0)
		if rej := messages(cs[0], "reject"); len(rej) == 1 {
			return rej[0]["why"].(string)
		}
		return ""
	}
	place(p, 630, 120, 550)
	p.vy = -40 // dropping onto the perch, not yet landed
	if why := pick(); why != "airborne" {
		t.Fatalf("mid-air pickup: %q", why)
	}
	place(p, 760, perch.top, 550) // level with the perch but off its edge
	if why := pick(); why != "reach" {
		t.Fatalf("pickup off the perch: %q", why)
	}
	place(p, 630, perch.top, 550)
	if why := pick(); why != "" || p.slots[1] != "kilnwheel" {
		t.Fatalf("grounded perch pickup: %q", why)
	}
}

func TestRoomClockReplaysTicksDroppedDuringAStall(t *testing.T) {
	r, _ := questing(t, 1)
	const period = time.Second / tickRate
	ticks := make(chan time.Time, 4)
	ticks <- t0.Add(period)
	ticks <- t0.Add(2 * period)
	ticks <- t0.Add(12 * period) // the process stalled through ten ticks
	ticks <- t0.Add(12*period + 5*time.Second)
	close(ticks)
	from := r.tick
	r.clock(testRegistry(), ticks, t0)
	// Clients stamp shots against wall time, so the tick count must keep it: 12 ticks, then a
	// second of the long stall replayed plus the current tick.
	if got := r.tick - from; got != 12+tickRate+1 {
		t.Fatalf("stepped %d ticks, want %d", got, 12+tickRate+1)
	}
}

func TestRoomClockBumpsTheEpochWhenAStallDropsTime(t *testing.T) {
	r, cs := questing(t, 1)
	const period = time.Second / tickRate
	ticks := make(chan time.Time, 2)
	ticks <- t0.Add(period)
	ticks <- t0.Add(5 * time.Second) // more than a second is dropped
	close(ticks)
	for len(cs[0].datagram) > 0 {
		<-cs[0].datagram
	}
	r.clock(testRegistry(), ticks, t0)
	var snap struct {
		E *int `json:"e"`
	}
	msg := <-cs[0].datagram
	if json.Unmarshal(msg, &snap); snap.E != nil {
		t.Fatalf("a steady clock tagged its snapshot with an epoch: %s", msg)
	}
	for len(cs[0].datagram) > 1 {
		<-cs[0].datagram
	}
	if json.Unmarshal(<-cs[0].datagram, &snap); r.epoch != 1 || snap.E == nil || *snap.E != 1 {
		t.Fatalf("epoch %d, snapshot epoch %v: clients cannot tell their clock must re-anchor", r.epoch, snap.E)
	}
}

func TestQuestPausesWhileTheSoloPlayerIsOffline(t *testing.T) {
	r, cs := questing(t, 1)
	p, q := r.players[0], r.quest
	q.relays = [2]bool{true, true}
	place(p, 0, 0, 1700) // in the open
	p.hp = 50
	q.state, q.timer = wardenWindup, 1 // the strike is due next tick
	tok := sha256.Sum256([]byte("rejoin"))
	p.tokenHash = tok
	r.detach(cs[0], false, t0)
	for range 4 * (wardenTicks[0] + wardenTicks[1] + wardenTicks[2] + wardenTicks[3]) {
		r.step(t0) // within the seat grace period
	}
	if p.hp != 50 || q.outcome != "" || q.state != wardenWindup || q.timer != 1 {
		t.Fatalf("offline solo: hp %.0f outcome %q state %d timer %d", p.hp, q.outcome, q.state, q.timer)
	}
	c := newClient()
	if _, err := r.attach("rejoin", c, t0); err != nil {
		t.Fatal(err)
	}
	r.datagram(c, dgram(p.recvSeq+1, [3]float64{0, 0, 0}))
	for range wardenTicks[wardenStrike] {
		r.step(t0)
	}
	if q.state != wardenStrike || p.hp != 0 {
		t.Fatalf("after reconnecting: state %d hp %.0f, want the Warden to resume its strike", q.state, p.hp)
	}
}

func TestReloadRejectEchoesItsID(t *testing.T) {
	r, cs := questing(t, 1)
	messages(cs[0], "")
	r.act(cs[0], action{T: "reload", ID: 7, Tick: float64(r.tick + 100)}, t0)
	if rej := messages(cs[0], "reject"); len(rej) != 1 || rej[0]["id"] != 7.0 {
		t.Fatalf("reload reject %v", rej)
	}
}

func TestInWindowFutureShotDoesNotFinishTheReload(t *testing.T) {
	r, cs := questing(t, 1)
	p := r.players[0]
	r.tick += 30
	p.mags["handgun"] = 0
	r.act(cs[0], action{T: "reload", Tick: float64(r.tick)}, t0)
	r.tick = int64(math.Ceil(p.reloadUntil)) - 2 // two ticks of the reload left
	if _, why := fire(r, cs[0], action{ID: 1, Tick: float64(r.tick + 2), Seq: p.ackSeq, W: "handgun", D: [3]float64{0, 0, 1}}); why != "reloading" {
		t.Fatalf("shot stamped at the reload's end: %q", why)
	}
	if p.reloading != "handgun" || p.mags["handgun"] != 0 {
		t.Fatalf("reload finished early: reloading %q mag %d", p.reloading, p.mags["handgun"])
	}
}
