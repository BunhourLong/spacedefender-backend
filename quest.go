package main

import "math"

// Wake the Warden: a cooperative parkour trail and boss clearing for 1 to 5 players.
// The course table, movement step and Warden timings mirror js/quest.js. Change both together.
const (
	jumpKey       = 32
	jumpV         = 500.0
	vaultV        = 620.0
	gravityStep   = 1100.0 * tickDT // vy lost per tick
	coyoteTicks   = 4               // a jump still starts this many ticks after leaving a ledge
	vaultReach    = 90.0
	failY         = -140.0 // falling below this returns the player to their last safe foothold
	safeInset     = 24.0
	interactReach = 170.0
	strikeDamage  = 50.0
	wardenHP      = 2400.0 // per contender: about 18 s of sustained Vector-9 fire each
	wardenX       = 0.0
	wardenZ       = 2450.0
	wardenRadius  = 110.0
	wardenTop     = 560.0 // above floorY
	wardenCore    = 330.0 // strike origin above floorY
)

// Warden states: idle -> windup (telegraph) -> strike -> recover.
const (
	wardenIdle = iota
	wardenWindup
	wardenStrike
	wardenRecover
)

var wardenTicks = [4]int{45, 54, 14, 36}

// block is a solid column. top is the eye lift (player.y) of someone standing on it;
// below it the block walls off movement, so ledges are platforms and obstacles alike.
type block struct {
	kind                string
	x0, x1, z0, z1, top float64
}

var (
	course = []block{
		{"ground", -300, 300, -200, 400, 0},      // trailhead; the ravine is z 400..640
		{"ground", -450, 450, 640, 1500, 0},      // mid-trail plateau
		{"trunk", -450, 450, 860, 920, 75},       // fallen trunk across the path
		{"ground", -800, -450, 1100, 1400, 30},   // raised relay Alpha ledge
		{"railing", -480, -450, 1100, 1400, 100}, // railing guarding Alpha, 70 above the ledge
		{"ground", 610, 900, 1100, 1400, 0},      // relay Beta ledge, one short jump east
		{"step", 400, 480, 150, 230, 55},         // hard route: stepping pillars over the void
		{"step", 560, 640, 300, 380, 105},
		perch,
		{"ground", -900, 900, 1540, 2800, 0}, // the clearing
		{"pillar", -480, -360, 1890, 2010, 400},
		{"pillar", 360, 480, 1890, 2010, 400},
		{"pillar", -260, -140, 2090, 2210, 400},
		{"pillar", 140, 260, 2090, 2210, 400},
		{"warden", -110, 110, 2340, 2560, 560},
	}
	perch     = block{"ground", 560, 700, 480, 620, 105}    // bonus perch at the end of the hard route
	gate      = block{"gate", -1600, 1600, 1500, 1540, 400} // spans past both relay ledges so no jump flanks it
	questGear = []station{{"kilnwheel", 630, 550}}
	relays    = [2]struct{ x, z, top float64 }{{-650, 1250, 30}, {760, 1250, 0}}
	// Cover pillars stop shots and Warden strikes; they reach well below the clearing floor.
	questCover = func() (out []box) {
		for _, b := range course {
			if b.kind == "pillar" {
				out = append(out, box{vec{b.x0, floorY - 600, b.z0}, vec{b.x1, floorY + b.top, b.z1}})
			}
		}
		return out
	}()
)

type quest struct {
	relays    [2]bool
	hp, maxHP float64
	state     int
	timer     int
	struck    [maxSeats]bool // already hit during the current strike
	outcome   string         // "victory" or "wipe" once decided
	resultAt  int64
}

func (q *quest) open() bool { return q.relays[0] && q.relays[1] }

func (b block) holds(x, z float64) bool {
	r := playerRadius
	return x > b.x0-r && x < b.x1+r && z > b.z0-r && z < b.z1+r
}

func (q *quest) solid() []block {
	if q.open() {
		return course
	}
	return append(course[:len(course):len(course)], gate)
}

func (q *quest) clear(x, z, y float64) bool {
	for _, b := range q.solid() {
		if b.holds(x, z) && y < b.top {
			return false
		}
	}
	return true
}

// ground is the highest surface under (x, z) at or below eye lift y.
func (q *quest) ground(x, z, y float64) float64 {
	g := math.Inf(-1)
	for _, b := range q.solid() {
		if b.holds(x, z) && b.top <= y && b.top > g {
			g = b.top
		}
	}
	return g
}

func vaultable(x, z, y float64) bool {
	r := playerRadius + vaultReach
	for _, b := range course {
		if (b.kind == "trunk" || b.kind == "railing") && y < b.top &&
			x > b.x0-r && x < b.x1+r && z > b.z0-r && z < b.z1+r {
			return true
		}
	}
	return false
}

func safeAt(x, z, y float64) bool {
	for _, b := range course {
		if (b.kind == "ground" || b.kind == "step") && b.top == y &&
			x > b.x0+safeInset && x < b.x1-safeInset && z > b.z0+safeInset && z < b.z1-safeInset {
			return true
		}
	}
	return false
}

// step advances one input tick: walk, jump or vault, gravity, landing and fall recovery.
// float64() conversions stop fused multiply-adds so the browser's prediction matches bit for bit.
func (q *quest) step(p *player, keys uint8, yaw float64) (moved, recovered bool) {
	moved = moveWithin(&p.x, &p.z, keys, yaw, walkSpeed, func(x, z float64) bool { return q.clear(x, z, p.y) })
	g := q.ground(p.x, p.z, p.y)
	if p.vy <= 0 && p.y <= g {
		p.air = 0
	} else {
		p.air = min(p.air+1, 15)
	}
	// shortcut: the jump buffer is a held Space (it jumps on the landing tick); a tap shorter than one
	// 33 ms input tick is not remembered. Send a buffered-press counter if players report lost jumps.
	if keys&jumpKey != 0 && p.air <= coyoteTicks {
		p.vy, p.air = jumpV, coyoteTicks+1
		if vaultable(p.x, p.z, p.y) {
			p.vy = vaultV
		}
	}
	p.vy -= gravityStep
	p.y += float64(p.vy * tickDT)
	if p.y <= g {
		p.y, p.vy = g, 0
	}
	if p.air == 0 && safeAt(p.x, p.z, p.y) {
		p.safe = vec{p.x, p.y, p.z}
	}
	if p.y < failY {
		p.x, p.y, p.z = p.safe.x, p.safe.y, p.safe.z
		p.vy, p.air = 0, 0
		recovered = true
	}
	return moved, recovered
}

func (r *room) questMove(p *player, keys uint8, yaw float64) bool {
	moved, recovered := r.quest.step(p, keys, yaw)
	if recovered {
		r.broadcast(map[string]any{"t": "recover", "seat": p.seat, "x": p.x, "y": p.y, "z": p.z})
	}
	return moved
}

// questSpawn places a contender at the trailhead, or at the clearing entrance on a checkpoint retry.
func questSpawn(p *player, clearing bool) {
	p.x, p.z = spawnPoint(p.seat)
	if clearing {
		p.x, p.z = float64(p.seat-2)*80, 1650
	}
	p.y, p.vy, p.air, p.hp = 0, 0, 0, 100
	p.safe = vec{p.x, p.y, p.z}
	p.record()
}

// readyForQuest needs every online seat (one is enough) to have confirmed its datagram path.
func (r *room) readyForQuest() bool {
	for _, p := range r.players {
		if p != nil && p.conn != nil && !p.udp {
			return false
		}
	}
	return true
}

func newQuest(contenders int, clearing bool) *quest {
	hp := wardenHP * float64(max(contenders, 1))
	return &quest{relays: [2]bool{clearing, clearing}, hp: hp, maxHP: hp, timer: wardenTicks[wardenIdle]}
}

func (r *room) questRow() [8]float64 {
	q := r.quest
	mask, open := 0.0, 0.0
	for i, on := range q.relays {
		if on {
			mask += float64(int(1) << i)
		}
	}
	if q.open() {
		open = 1
	}
	return [8]float64{mask, open, wardenX, wardenZ, math.Ceil(q.hp), q.maxHP, float64(q.state), float64(q.timer)}
}

func (r *room) questJSON() map[string]any {
	return map[string]any{"t": "quest", "q": r.questRow(), "checkpoint": r.checkpoint, "tick": r.tick}
}

// interact activates the inactive relay within reach. Both relays open the gate,
// wake the Warden and save the shared clearing checkpoint.
func (r *room) interact(p *player) string {
	q := r.quest
	if q == nil {
		return "mode"
	}
	for i, relay := range relays {
		if q.relays[i] || math.Hypot(relay.x-p.x, relay.z-p.z) > interactReach || math.Abs(p.y-relay.top) > 20 {
			continue
		}
		q.relays[i] = true
		msg := r.questJSON()
		msg["relay"], msg["by"] = i, p.seat
		if q.open() {
			r.checkpoint = "clearing"
			q.state, q.timer = wardenIdle, wardenTicks[wardenIdle]
			msg["checkpoint"], msg["saved"] = r.checkpoint, true
		}
		r.broadcast(msg)
		return ""
	}
	return "reach"
}

func (r *room) questOver(outcome string) {
	q := r.quest
	q.outcome, q.resultAt = outcome, r.tick+45
	if outcome == "victory" {
		r.checkpoint = ""
	}
	r.broadcast(r.questJSON())
}

// exposed reports whether the Warden's core sees the player's eye past the cover pillars.
func exposed(p *player) bool {
	core := vec{wardenX, floorY + wardenCore, wardenZ}
	d := vec{p.x, p.y, p.z}.sub(core)
	dist := math.Sqrt(d.dot(d))
	return dist == 0 || boxDistance(core, d.mul(1/dist), questCover) >= dist
}

// wardenShot is where a shot ray enters the Warden, or +Inf when it misses or cover stops it.
func wardenShot(o, d vec) float64 {
	fx, fz := o.x-wardenX, o.z-wardenZ
	a := d.x*d.x + d.z*d.z
	b := fx*d.x + fz*d.z
	c := fx*fx + fz*fz - wardenRadius*wardenRadius
	if a < 1e-12 || b*b-a*c < 0 {
		return math.Inf(1)
	}
	t := (-b - math.Sqrt(b*b-a*c)) / a
	if y := o.y + d.y*t; t <= 0 || y < floorY || y > floorY+wardenTop || boxDistance(o, d, questCover) < t {
		return math.Inf(1)
	}
	return t
}

func (r *room) stepQuest() {
	q := r.quest
	if q.resultAt != 0 {
		if r.tick >= q.resultAt {
			r.finish()
		}
		return
	}
	alive, online, onlineAlive := false, 0, 0
	for _, p := range r.players {
		if p == nil || !p.contender {
			continue
		}
		if p.conn != nil {
			online++
		}
		if p.hp > 0 {
			alive = true
			p.finishReload(float64(r.tick))
			if p.conn != nil {
				onlineAlive++
			}
		}
	}
	// An offline survivor keeps its seat through the grace period but cannot stall the squad's retry.
	// With nobody online (a solo reconnect) the quest waits for the seat instead.
	if !alive || online > 0 && onlineAlive == 0 {
		r.questOver("wipe")
		return
	}
	if online == 0 || !q.open() {
		return // the Warden waits while every contender is offline, so a solo player can reconnect
	}
	if q.timer--; q.timer <= 0 {
		q.state = (q.state + 1) % 4
		q.timer = wardenTicks[q.state]
		q.struck = [maxSeats]bool{}
	}
	if q.state != wardenStrike {
		return
	}
	for _, p := range r.players {
		if p != nil && p.contender && p.hp > 0 && !q.struck[p.seat] && exposed(p) {
			q.struck[p.seat] = true
			p.hp = max(0, p.hp-strikeDamage)
		}
	}
}
