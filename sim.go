package main

import (
	"math"
	"math/rand/v2"
	"slices"
)

// Range geometry, weapons and scoring mirror the browser client
// (js/range.js, js/weapons.js, js/game.js, js/soldier.js). Change both together.
const (
	tickRate      = 30
	tickDT        = 1.0 / tickRate
	floorY        = -260.0
	playerRadius  = 32.0
	walkSpeed     = 480.0
	stationReach  = 145.0
	soldierRadius = 30.0 // vertical hit cylinder that encloses the drawn soldier
	soldierTop    = 30.0 // helmet crown above eye height
	dropTicks     = 45   // descent onto the deck at the start of a run
	dropHeight    = 420.0
	comboTicks    = 3.4 * tickRate
	maxCombo      = 8
	fireWindow    = 20 // fire ticks may lag the server by up to 2/3 s
)

type vec struct{ x, y, z float64 }

func (a vec) add(b vec) vec                 { return vec{a.x + b.x, a.y + b.y, a.z + b.z} }
func (a vec) sub(b vec) vec                 { return vec{a.x - b.x, a.y - b.y, a.z - b.z} }
func (a vec) mul(k float64) vec             { return vec{a.x * k, a.y * k, a.z * k} }
func (a vec) dot(b vec) float64             { return a.x*b.x + a.y*b.y + a.z*b.z }
func (a vec) cross(b vec) vec               { return vec{a.y*b.z - a.z*b.y, a.z*b.x - a.x*b.z, a.x*b.y - a.y*b.x} }
func (a vec) unit() vec                     { return a.mul(1 / math.Sqrt(a.dot(a))) }
func (a vec) axis(i int) float64            { return [3]float64{a.x, a.y, a.z}[i] }
func (b box) axis(i int) (float64, float64) { return b.min.axis(i), b.max.axis(i) }

type box struct{ min, max vec }

type station struct {
	id   string
	x, z float64
}

var (
	deck     = struct{ left, right, back, front float64 }{-1102, 1102, -362, 1442}
	stations = []station{
		{"handgun", -145, 100}, {"shotgun", -420, 390}, {"sniper", 420, 390}, {"ternburst", 0, 385},
		{"kilnwheel", -810, 665}, {"slipfin", 810, 665}, {"parallax", 0, 1040},
	}
	cover = []box{
		{vec{-154, floorY, 635}, vec{154, -43, 735}},
		{vec{-650, floorY, 870}, vec{-514, 90, 1010}},
		{vec{514, floorY, 870}, vec{650, 90, 1010}},
	}
)

type weapon struct {
	mag                                         int
	rpm, damage                                 float64
	pellets                                     int
	spread, adsSpread, reload, scoreMult, bloom float64
	falloffStart, falloffEnd, falloffMin        float64
	charge                                      bool
}

var weapons = map[string]weapon{
	"handgun":   {mag: 12, rpm: 340, damage: 34, pellets: 1, spread: 0.006, adsSpread: 0.0022, reload: 1.05, scoreMult: 1, bloom: 0.32},
	"shotgun":   {mag: 6, rpm: 72, damage: 19, pellets: 8, spread: 0.052, adsSpread: 0.034, reload: 2.35, scoreMult: 1.15, bloom: 1.5, falloffStart: 350, falloffEnd: 1700, falloffMin: 0.35},
	"sniper":    {mag: 5, rpm: 46, damage: 260, pellets: 1, spread: 0.0012, adsSpread: 0.00035, reload: 2.1, scoreMult: 1.4, bloom: 0.85},
	"ternburst": {mag: 18, rpm: 920, damage: 28, pellets: 1, spread: 0.013, adsSpread: 0.005, reload: 1.45, scoreMult: 1.08, bloom: 0.27, falloffStart: 750, falloffEnd: 1900, falloffMin: 0.66},
	"kilnwheel": {mag: 45, rpm: 580, damage: 23, pellets: 1, spread: 0.021, adsSpread: 0.013, reload: 2.45, scoreMult: 1.04, bloom: 0.2, falloffStart: 780, falloffEnd: 2200, falloffMin: 0.65},
	"slipfin":   {mag: 28, rpm: 1040, damage: 18, pellets: 1, spread: 0.032, adsSpread: 0.021, reload: 1.2, scoreMult: 1, bloom: 0.3, falloffStart: 360, falloffEnd: 1300, falloffMin: 0.32},
	"parallax":  {mag: 7, rpm: 105, damage: 180, pellets: 1, spread: 0.012, adsSpread: 0.006, reload: 1.8, scoreMult: 1.24, bloom: 0.42, charge: true},
}

type targetKind struct {
	name              string
	radius, hp, score float64
	speed             float64
}

var kinds = []targetKind{
	{"drone", 55, 60, 100, 70}, {"heavy", 78, 120, 260, 44}, {"bullseye", 66, 1, 180, 56}, {"gold", 46, 1, 500, 96},
}

// waveMix holds cumulative drone/heavy/bullseye/gold odds per wave (pickType in js/game.js).
var waveMix = [4][4]float64{{0.78, 0.78, 1, 1}, {0.5, 0.74, 1, 1}, {0.32, 0.48, 0.78, 1}, {0.26, 0.54, 0.78, 1}}

var waves = []struct {
	spawn float64
	max   int
}{{1.2, 4}, {0.95, 5}, {0.8, 7}, {0.62, 9}}

type target struct {
	ID    int     `json:"id"`
	Kind  int     `json:"k"`
	Spawn int64   `json:"s"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Z     float64 `json:"z"`
	VX    float64 `json:"vx"`
	VZ    float64 `json:"vz"`
	Phase float64 `json:"ph"`
	Bob   float64 `json:"b"`
	Life  int64   `json:"l"`
	HP    float64 `json:"hp"`
}

// at is the target centre at a (fractional) tick; clients evaluate the same function.
func (t *target) at(tick float64) vec {
	age := (tick - float64(t.Spawn)) / tickRate
	return vec{t.X + t.VX*age, t.Y + math.Sin(age*1.25+t.Phase)*t.Bob, t.Z + t.VZ*age}
}

func clearAt(x, z float64) bool {
	r := playerRadius
	if x < deck.left+r || x > deck.right-r || z < deck.back+r || z > deck.front-r {
		return false
	}
	for _, b := range cover {
		if x > b.min.x-r && x < b.max.x+r && z > b.min.z-r && z < b.max.z+r {
			return false
		}
	}
	return true
}

// move ports SD.Range.move for one fixed tick.
func move(x, z *float64, keys uint8, yaw float64) bool {
	return moveWithin(x, z, keys, yaw, walkSpeed, clearAt)
}

func moveWithin(x, z *float64, keys uint8, yaw, speed float64, clear func(float64, float64) bool) bool {
	stride := float64(keys&1) - float64(keys>>2&1)
	strafe := float64(keys>>3&1) - float64(keys>>1&1)
	if stride == 0 && strafe == 0 {
		return false
	}
	step := tickDT * speed / math.Hypot(strafe, stride)
	c, s := math.Cos(yaw), math.Sin(yaw)
	nx := *x + (c*strafe+s*stride)*step
	nz := *z + (c*stride-s*strafe)*step
	moved := false
	if nx != *x && clear(nx, *z) {
		*x, moved = nx, true
	}
	if nz != *z && clear(*x, nz) {
		*z, moved = nz, true
	}
	return moved
}

func coverDistance(o, d vec) float64 { return boxDistance(o, d, cover) }

// boxDistance is where a ray first enters one of the boxes, or +Inf.
func boxDistance(o, d vec, boxes []box) float64 {
	closest := math.Inf(1)
	for _, b := range boxes {
		enter, leave := 0.0, closest
		for i := range 3 {
			lo, hi := b.axis(i)
			if math.Abs(d.axis(i)) < 1e-9 {
				if o.axis(i) < lo || o.axis(i) > hi {
					leave = -1
				}
				continue
			}
			a, c := (lo-o.axis(i))/d.axis(i), (hi-o.axis(i))/d.axis(i)
			enter, leave = max(enter, min(a, c)), min(leave, max(a, c))
		}
		if enter <= leave {
			closest = enter
		}
	}
	return closest
}

// soldierDistance is where a ray enters a soldier's hit cylinder, or +Inf.
func soldierDistance(o, d vec, x, z, eye float64) float64 {
	fx, fz := o.x-x, o.z-z
	a := d.x*d.x + d.z*d.z
	b := fx*d.x + fz*d.z
	c := fx*fx + fz*fz - soldierRadius*soldierRadius
	if a < 1e-12 || b*b-a*c < 0 {
		return math.Inf(1)
	}
	t := (-b - math.Sqrt(b*b-a*c)) / a
	if t <= 0 {
		return math.Inf(1)
	}
	if y := o.y + d.y*t; y < floorY || y > eye+soldierTop {
		return math.Inf(1)
	}
	return t
}

func smoothstep(a, b, x float64) float64 {
	t := min(max((x-a)/(b-a), 0), 1)
	return t * t * (3 - 2*t)
}

func lerp(a, b, t float64) float64 { return a + (b-a)*t }

// eyeY is a soldier's eye height during the opening descent.
func (r *room) eyeY(tick float64) float64 {
	k := min(max((tick-float64(r.start))/dropTicks, 0), 1)
	return dropHeight * (1 - k) * (1 - k)
}

func spawnPoint(seat int) (float64, float64) { return float64(seat-2) * 60, 0 }

func (r *room) spawnTarget() {
	missionTicks := r.tick - r.start
	wave := min(3, int(missionTicks/(15*tickRate)))
	roll := r.rng.Float64()
	kind := slices.IndexFunc(waveMix[wave][:], func(limit float64) bool { return roll < limit })
	k := kinds[kind]
	r.nextTarget++
	t := &target{
		ID: r.nextTarget, Kind: kind, Spawn: r.tick,
		X: r.rng.Float64()*1800 - 900, Y: r.rng.Float64()*480 - 100, Z: 1150 + r.rng.Float64()*1150,
		VX: (r.rng.Float64()*2 - 1) * k.speed * (0.55 + r.rng.Float64()*0.6), VZ: r.rng.Float64()*32 - 18,
		Phase: r.rng.Float64() * 2 * math.Pi, Bob: 8 + r.rng.Float64()*14,
		Life: int64((7.5 + r.rng.Float64()*3.5) * tickRate), HP: k.hp,
	}
	r.targets = append(r.targets, t)
	r.spawned = append(r.spawned, t)
}

// stepRun advances one playing tick: spawn pacing, expiry, combos and the timer.
func (r *room) stepRun() {
	r.targets = slices.DeleteFunc(r.targets, func(t *target) bool { return r.tick-t.Spawn > t.Life })
	online := 0
	for _, p := range r.players {
		if p != nil {
			if p.conn != nil {
				online++
			}
			p.finishReload(float64(r.tick))
			if float64(r.tick) > p.comboUntil {
				p.combo, p.comboMult = 0, 1
			}
		}
	}
	w := waves[min(3, int((r.tick-r.start)/(15*tickRate)))]
	if r.tick >= r.spawnAt {
		if len(r.targets) < w.max+2*max(online-1, 0) {
			r.spawnTarget()
			r.spawnAt = r.tick + int64(w.spawn*(0.75+r.rng.Float64()*0.5)*tickRate)
		} else {
			r.spawnAt = r.tick + 8
		}
	}
	if r.tick >= r.end {
		r.finish()
	}
}

type fireAction struct {
	id      int
	tick    float64
	seq     uint32
	weapon  string
	dir     vec
	power   float64
	charged bool
}

type hit struct {
	target *target
	zone   int
}

func (w weapon) shotDamage(power, distance float64) float64 {
	damage := w.damage
	if w.charge {
		damage *= lerp(0.28, 1, power)
	}
	if w.falloffEnd > 0 {
		damage *= lerp(1, w.falloffMin, smoothstep(w.falloffStart, w.falloffEnd, distance))
	}
	return damage
}

// fire validates and resolves one shot. It returns the reason when rejected.
func (r *room) fire(p *player, a fireAction) (map[string]any, string) {
	w, ok := weapons[a.weapon]
	now := float64(r.tick)
	late := a.tick < now-fireWindow || a.tick > now+3 || a.tick < p.lastFire
	p.finishReload(now) // server time: a stamp ahead of it must not end the reload early
	switch {
	case !ok || a.weapon != p.current:
		return nil, "weapon"
	case late:
		return nil, "tick"
	case p.reloading == a.weapon:
		return nil, "reloading"
	case p.mags[a.weapon] <= 0:
		return nil, "empty"
	// shortcut: rate, magazine and reload are enforced; burst pauses and Kilnwheel heat are
	// client-side only (the rpm bound still caps damage). Model them here before competitive play.
	case a.tick-p.lastShot[a.weapon] < 0.7*60/w.rpm*tickRate:
		return nil, "rate"
	case w.charge != a.charged || a.power < 0 || a.power > 1:
		return nil, "power"
	case w.charge && a.power > (a.tick-p.lastShot[a.weapon])/(0.95*tickRate)+0.1:
		return nil, "power"
	}
	if l := a.dir.dot(a.dir); !(l > 0.25 && l < 4) {
		return nil, "aim"
	}
	d := a.dir.unit()
	origin, ok := p.positionAt(a.seq)
	if !ok {
		return nil, "seq"
	}
	if !r.squad() {
		origin.y = r.eyeY(a.tick)
	}

	p.bloom *= math.Exp(-5.5 * (a.tick - p.lastFire) / tickRate)
	ads := 0.0
	if p.keys&16 != 0 {
		ads = 1
	}
	spread := lerp(w.spread, w.adsSpread, ads)
	if p.moved && a.weapon != "slipfin" {
		spread += 0.004
	}
	if w.charge {
		spread *= lerp(1.35, 0.17, a.power)
	}
	spread += p.bloom * 0.0035 * (1 - ads*0.55)
	p.bloom = min(3.2, p.bloom+w.bloom)
	p.mags[a.weapon]--
	p.lastShot[a.weapon], p.lastFire = a.tick, a.tick
	p.firedTick = r.tick
	p.shots++
	p.comboUntil = a.tick + comboTicks

	u := d.cross(vec{0, 1, 0})
	if u.dot(u) < 1e-9 {
		u = vec{1, 0, 0}
	}
	u = u.unit()
	v := u.cross(d)
	hits, kills := [][3]float64{}, [][3]float64{}
	hitAny := false
	eliminated := []int{}
	for range w.pellets {
		phi, rad := r.rng.Float64()*2*math.Pi, math.Sqrt(r.rng.Float64())*math.Tan(spread)
		ray := d.add(u.mul(math.Cos(phi) * rad)).add(v.mul(math.Sin(phi) * rad)).unit()
		if r.survival != nil {
			if victim, distance := r.survivalTarget(p, origin, ray); victim != nil {
				hitAny = true
				victim.hp = max(0, victim.hp-w.shotDamage(a.power, distance))
				if victim.hp == 0 {
					eliminated = append(eliminated, victim.seat)
					p.kills++
					p.score += 100
				}
			}
			continue
		}
		if q := r.quest; q != nil {
			// Co-op: shots never touch squadmates; the Warden only takes damage once the clearing is open.
			if distance := wardenShot(origin, ray); !math.IsInf(distance, 1) {
				hitAny = true
				if q.open() && q.hp > 0 && q.resultAt == 0 {
					damage := min(q.hp, w.shotDamage(a.power, distance))
					q.hp -= damage
					p.score += int(math.Round(damage))
					if q.hp <= 0 {
						p.kills++
						r.questOver("victory")
					}
				}
			}
			continue
		}
		best := coverDistance(origin, ray)
		for _, o := range r.players {
			if o != nil && o != p && o.conn != nil {
				best = min(best, soldierDistance(origin, ray, o.x, o.z, r.eyeY(a.tick)))
			}
		}
		var h *hit
		for _, t := range r.targets {
			if t.HP <= 0 || float64(t.Spawn) > a.tick {
				continue
			}
			k := kinds[t.Kind]
			c := t.at(a.tick).sub(origin)
			along := c.dot(ray)
			if along <= 0 || along >= best {
				continue
			}
			radius := k.radius * 0.94
			if t.Kind == 2 {
				radius = k.radius
			}
			off := c.sub(ray.mul(along))
			if d2 := off.dot(off); d2 <= radius*radius {
				best = along
				h = &hit{t, 1}
				if math.Sqrt(d2)/radius < 0.33 {
					h.zone = 2
				}
			}
		}
		if h == nil {
			continue
		}
		hitAny = true
		t := h.target
		t.HP -= w.shotDamage(a.power, best)
		if h.zone == 2 && t.Kind == 2 {
			p.bullseyes++
		}
		hits = append(hits, [3]float64{float64(t.ID), float64(h.zone), math.Max(0, math.Round(t.HP))})
		if t.HP > 0 {
			continue
		}
		k := kinds[t.Kind]
		zoneMult := 1.0
		if h.zone == 2 {
			zoneMult = 1.5
			if t.Kind == 2 {
				zoneMult = 2
			}
		}
		points := math.Round(k.score*zoneMult*w.scoreMult*float64(p.comboMult)/5) * 5
		p.score += int(points)
		p.kills++
		p.combo++
		p.comboMult = min(maxCombo, 1+p.combo/3)
		p.bestCombo = max(p.bestCombo, p.comboMult)
		kills = append(kills, [3]float64{float64(t.ID), points, float64(h.zone)})
		if t.Kind == 3 {
			r.end = min(r.end+2*tickRate, r.tick+r.runTicks())
			r.broadcast(map[string]any{"t": "end", "end": r.end})
		}
	}
	if hitAny {
		p.hits++
	}
	r.targets = slices.DeleteFunc(r.targets, func(t *target) bool { return t.HP <= 0 })
	msg := map[string]any{
		"t": "shot", "seat": p.seat, "id": a.id, "w": a.weapon,
		"o": [3]float64{origin.x, origin.y, origin.z}, "d": [3]float64{d.x, d.y, d.z},
		"hits": hits, "kills": kills, "st": p.statsJSON(),
	}
	if r.survival != nil {
		msg["hitPlayer"], msg["eliminated"] = hitAny, eliminated
		r.checkSurvivor()
	}
	if r.quest != nil {
		msg["hitBoss"] = hitAny
	}
	return msg, ""
}

func (r *room) reload(p *player, tick float64) string {
	w := weapons[p.current]
	if tick < float64(r.tick)-fireWindow || tick > float64(r.tick)+3 {
		return "tick"
	}
	p.finishReload(float64(r.tick))
	if p.reloading == "" && p.mags[p.current] < w.mag {
		p.reloading, p.reloadUntil = p.current, tick+w.reload*tickRate*0.8
	}
	return ""
}

func (r *room) pickup(p *player, id string, slot int) string {
	if slot < 1 || slot > 2 || slices.Contains(p.slots[:], id) {
		return "slot"
	}
	available := stations
	if r.survival != nil {
		if p.fall > 0 {
			return "airborne"
		}
		available = r.survival.stations
	}
	if r.quest != nil {
		available = questGear
	}
	i := slices.IndexFunc(available, func(s station) bool { return s.id == id })
	if i < 0 {
		return "station"
	}
	s := available[i]
	dist := math.Hypot(s.x-p.x, s.z-p.z)
	if dist > stationReach+24 {
		return "reach"
	}
	if r.quest != nil {
		// The bonus gear sits on the perch at the end of the hard route; take it standing there.
		if !perch.holds(p.x, p.z) {
			return "reach"
		}
		if p.vy != 0 || p.y != perch.top {
			return "airborne"
		}
	} else if eye := (vec{p.x, r.eyeY(float64(r.tick)), p.z}); dist > 0 {
		ray := vec{s.x - p.x, floorY + 112 - eye.y, s.z - p.z}.mul(1 / dist)
		if r.survival != nil {
			eye.y = p.y
			ray.y = (r.survival.ground(s.x, s.z) + 112 - eye.y) / dist
			if !r.survival.clearShot(eye, ray, dist) {
				return "cover"
			}
		} else if coverDistance(eye, ray) < dist {
			return "cover"
		}
	}
	replaced := p.slots[slot]
	p.slots[slot] = id
	if p.current == replaced {
		p.current, p.bloom, p.reloading = id, 0, ""
	}
	return ""
}

func (r *room) switchTo(p *player, slot int) string {
	if slot < 0 || slot > 2 || p.slots[slot] == "" {
		return "slot"
	}
	if p.current != p.slots[slot] {
		p.current, p.bloom, p.reloading = p.slots[slot], 0, ""
	}
	return ""
}

func rank(score int, accuracy float64) string {
	acc := accuracy / 100
	switch {
	case score >= 9000 && acc >= 0.6:
		return "S"
	case score >= 6500 && acc >= 0.45:
		return "A"
	case score >= 4200:
		return "B"
	case score >= 2200:
		return "C"
	}
	return "D"
}

func newRNG() *rand.Rand { return rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) }
