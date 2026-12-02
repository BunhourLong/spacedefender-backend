package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"math"
	mrand "math/rand/v2"
	"sync"
	"time"
)

const (
	maxSeats     = 5
	maxRooms     = 256
	tombstoneTTL = 30 * time.Minute
	roomAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	roomIDLength = 6
	inputQueue   = 6
	historySize  = 64
)

var (
	errUnknown = errors.New("unknown")
	errExpired = errors.New("expired")
	errFull    = errors.New("full")
	errBusy    = errors.New("busy")
	errPlaying = errors.New("playing")
)

var callsigns = [maxSeats]string{"ARROW", "HALO", "CROSS", "KITE", "STRATA"}

type config struct {
	seatGrace time.Duration // how long a disconnected seat (and its score) is held
	emptyTTL  time.Duration // how long a room without connected players survives
	runLength time.Duration
	mapSeed   uint32
}

// client is one attached WebTransport session. The room never blocks on it:
// sends drop (datagrams) or disconnect the client (reliable) when its queue is full.
type client struct {
	reliable chan []byte
	datagram chan []byte
	kick     func(reason string)
}

func (c *client) send(msg []byte) {
	select {
	case c.reliable <- msg:
	default:
		c.kick("slow")
	}
}

func (c *client) sendDatagram(msg []byte) {
	select {
	case c.datagram <- msg:
	default:
	}
}

type input struct {
	seq   uint32
	keys  uint8
	yaw   float64
	pitch float64
}

type player struct {
	seat      int
	tokenHash [32]byte
	conn      *client
	offline   time.Time
	udp       bool

	recvSeq, ackSeq uint32
	queue           []input
	credit          int
	keys            uint8
	yaw, pitch      float64
	moved           bool
	x, z            float64
	history         [historySize]seqPos
	lastInput       int64

	y, fall, hp float64
	braked      bool
	contender   bool
	vy          float64 // quest: vertical speed
	air         int     // quest: ticks since the last foothold
	safe        vec     // quest: last safe foothold

	slots       [3]string
	current     string
	mags        map[string]int
	lastShot    map[string]float64
	lastFire    float64
	reloading   string // weapon being reloaded until reloadUntil; switching away cancels it
	reloadUntil float64
	bloom       float64
	firedTick   int64

	score, shots, hits, kills, bullseyes int
	combo, comboMult, bestCombo          int
	comboUntil                           float64
}

func (p *player) resetRun(tick int64) {
	p.x, p.z = spawnPoint(p.seat)
	p.y, p.fall, p.hp, p.braked, p.contender = 0, 0, 0, false, false
	p.vy, p.air = 0, 0
	p.yaw, p.pitch, p.keys, p.moved = 0, 0, 0, false
	p.queue = p.queue[:0]
	p.history = [historySize]seqPos{}
	p.record()
	p.slots = [3]string{"handgun"}
	p.current = "handgun"
	p.mags, p.lastShot = map[string]int{}, map[string]float64{}
	for id, w := range weapons {
		p.mags[id], p.lastShot[id] = w.mag, math.Inf(-1)
	}
	p.lastFire, p.reloading, p.bloom, p.firedTick = float64(tick), "", 0, -100
	p.score, p.shots, p.hits, p.kills, p.bullseyes = 0, 0, 0, 0, 0
	p.combo, p.comboMult, p.bestCombo, p.comboUntil = 0, 1, 1, 0
}

type seqPos struct {
	seq uint32
	pos vec
	ok  bool
}

func (p *player) record() {
	p.history[p.ackSeq%historySize] = seqPos{p.ackSeq, vec{p.x, p.y, p.z}, true}
}

// positionAt is the authoritative position after input seq, for shots fired at that input.
// Only inputs within the fire window are accepted: older ones would let a shot start
// from a stale, exposed spot; newer ones are still in flight, so the latest position stands in.
func (p *player) positionAt(seq uint32) (vec, bool) {
	if seq > p.ackSeq {
		return vec{p.x, p.y, p.z}, seq-p.ackSeq <= fireWindow
	}
	h := p.history[seq%historySize]
	return h.pos, p.ackSeq-seq <= fireWindow && h.ok && h.seq == seq
}

// finishReload refills the magazine once a reload has run its course.
func (p *player) finishReload(tick float64) {
	if p.reloading != "" && tick >= p.reloadUntil {
		p.mags[p.reloading] = weapons[p.reloading].mag
		p.reloading = ""
	}
}

func (p *player) accuracy() float64 {
	if p.shots == 0 {
		return 100
	}
	return math.Round(float64(p.hits) / float64(p.shots) * 100)
}

func (p *player) statsJSON() map[string]any {
	return map[string]any{"score": p.score, "combo": p.comboMult, "cu": p.comboUntil, "shots": p.shots,
		"hits": p.hits, "kills": p.kills, "bull": p.bullseyes, "best": p.bestCombo, "acc": p.accuracy()}
}

func (p *player) loadoutJSON() map[string]any {
	return map[string]any{"t": "loadout", "seat": p.seat, "slots": p.slots, "cur": p.current}
}

type perf struct {
	ticks      int
	total, top time.Duration
	began      time.Time
}

type room struct {
	id  string
	cfg config

	mu         sync.Mutex
	closed     bool
	players    [maxSeats]*player
	host       int
	phase      string
	tick       int64
	lastOnline time.Time

	start, end, spawnAt int64
	targets, spawned    []*target
	nextTarget          int
	rng                 *mrand.Rand
	perf                perf
	results             []byte
	survival            *survival
	quest               *quest
	checkpoint          string // quest checkpoint saved for a squad retry ("clearing" or "")
	epoch               int    // bumped when a stall drops wall time from the tick clock
}

// squad is true when every online seat plays one body with HP (survival or quest).
func (r *room) squad() bool { return r.survival != nil || r.quest != nil }

type admission struct {
	Room  string `json:"room"`
	Seat  int    `json:"seat"`
	Token string `json:"token"`
}

type registry struct {
	cfg     config
	run     func(*room) // starts a room's tick loop; tests drive rooms by hand
	mu      sync.Mutex
	rooms   map[string]*room
	expired map[string]time.Time
}

func newRegistry(cfg config) *registry {
	g := &registry{cfg: cfg, rooms: map[string]*room{}, expired: map[string]time.Time{}}
	g.run = func(r *room) { go r.loop(g) }
	return g
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never fails on supported platforms
	return base64.RawURLEncoding.EncodeToString(b)
}

func validRoomID(id string) bool {
	if len(id) != roomIDLength {
		return false
	}
	for _, c := range id {
		if !containsRune(roomAlphabet, c) {
			return false
		}
	}
	return true
}

func containsRune(s string, c rune) bool {
	for _, x := range s {
		if x == c {
			return true
		}
	}
	return false
}

func (g *registry) create(now time.Time) (admission, error) {
	g.mu.Lock()
	for id, at := range g.expired {
		if now.Sub(at) > tombstoneTTL {
			delete(g.expired, id)
		}
	}
	if len(g.rooms) >= maxRooms {
		g.mu.Unlock()
		return admission{}, errBusy
	}
	var id string
	for id == "" || g.rooms[id] != nil || !g.expired[id].IsZero() {
		b := make([]byte, roomIDLength)
		_, _ = rand.Read(b)
		for i := range b {
			b[i] = roomAlphabet[int(b[i])%len(roomAlphabet)] // 256 % 32 == 0: unbiased
		}
		id = string(b)
	}
	r := &room{id: id, cfg: g.cfg, host: -1, phase: "lobby", lastOnline: now, rng: newRNG()}
	g.rooms[id] = r
	g.mu.Unlock()
	g.run(r)
	return r.admit("", now)
}

func (g *registry) lookup(id string) (*room, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r := g.rooms[id]; r != nil {
		return r, nil
	}
	if _, ok := g.expired[id]; ok {
		return nil, errExpired
	}
	return nil, errUnknown
}

func (g *registry) join(id, token string, now time.Time) (admission, error) {
	if !validRoomID(id) {
		return admission{}, errUnknown
	}
	r, err := g.lookup(id)
	if err != nil {
		return admission{}, err
	}
	return r.admit(token, now)
}

func (g *registry) remove(r *room, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.rooms[r.id] == r {
		delete(g.rooms, r.id)
		g.expired[r.id] = now
	}
}

func (r *room) find(token string) *player {
	h := sha256.Sum256([]byte(token))
	for _, p := range r.players {
		if p != nil && subtle.ConstantTimeCompare(p.tokenHash[:], h[:]) == 1 {
			return p
		}
	}
	return nil
}

// admit reserves a seat, or returns the caller's seat when the token is theirs.
func (r *room) admit(token string, now time.Time) (admission, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return admission{}, errExpired
	}
	if p := r.find(token); token != "" && p != nil {
		if p.conn == nil {
			p.offline = now
		}
		return admission{r.id, p.seat, token}, nil
	}
	if r.squad() && r.phase == "playing" {
		return admission{}, errPlaying
	}
	seat := -1
	for i, p := range r.players {
		if p == nil {
			seat = i
			break
		}
	}
	if seat < 0 {
		return admission{}, errFull
	}
	token = randomToken()
	p := &player{seat: seat, tokenHash: sha256.Sum256([]byte(token)), offline: now}
	p.resetRun(r.tick)
	r.players[seat] = p
	r.electHost()
	r.broadcastRoom()
	return admission{r.id, seat, token}, nil
}

// attach binds a session to the token's seat, replacing an older session.
func (r *room) attach(token string, c *client, now time.Time) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errExpired
	}
	p := r.find(token)
	if p == nil {
		return 0, errUnknown
	}
	if p.conn != nil && p.conn != c {
		p.conn.kick("replaced")
	}
	p.conn, p.offline, p.udp, r.lastOnline = c, time.Time{}, false, now
	// A new session numbers its input datagrams from 1 again, and a reload in progress was lost with the page.
	p.recvSeq, p.ackSeq, p.queue, p.reloading = 0, 0, nil, ""
	p.keys = 0
	p.history = [historySize]seqPos{}
	p.record()
	r.electHost()
	c.send(mustJSON(map[string]any{"t": "welcome", "seat": p.seat, "room": r.id, "tick": r.tick}))
	r.broadcastRoom()
	switch r.phase {
	case "playing":
		c.send(r.runJSON(p))
		r.broadcast(p.loadoutJSON()) // a reused or new seat replaces what peers knew about it
	case "results":
		c.send(r.results)
	}
	return p.seat, nil
}

// detach marks the session's seat offline; leave also gives the seat up.
func (r *room) detach(c *client, leave bool, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, p := range r.players {
		if p != nil && p.conn == c {
			p.conn, p.offline = nil, now
			p.keys, p.queue = 0, nil
			if leave {
				if r.phase == "playing" && r.squad() && p.contender {
					p.hp, p.tokenHash = 0, [32]byte{}
				} else {
					r.players[i] = nil
				}
			}
			r.electHost()
			r.broadcastRoom()
		}
	}
}

// electHost keeps a connected host, preferring the lowest connected seat.
func (r *room) electHost() {
	if h := r.host; h >= 0 && r.players[h] != nil && r.players[h].conn != nil {
		return
	}
	for _, p := range r.players {
		if p != nil && p.conn != nil {
			r.host = p.seat
			return
		}
	}
	if r.host >= 0 && r.players[r.host] != nil {
		return
	}
	r.host = -1
	for _, p := range r.players {
		if p != nil {
			r.host = p.seat
			return
		}
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only fixed server-built values are marshalled
	}
	return b
}

func (r *room) broadcast(v any) {
	msg := mustJSON(v)
	for _, p := range r.players {
		if p != nil && p.conn != nil {
			p.conn.send(msg)
		}
	}
}

func (r *room) broadcastRoom() {
	players := []map[string]any{}
	for _, p := range r.players {
		if p != nil {
			players = append(players, map[string]any{"seat": p.seat, "callsign": callsigns[p.seat],
				"online": p.conn != nil, "udp": p.udp})
		}
	}
	mode, mapName := "range", "orbital"
	if r.survival != nil {
		mode, mapName = "survival", r.survival.name
	}
	if r.quest != nil {
		mode, mapName = "quest", "warden"
	}
	r.broadcast(map[string]any{"t": "room", "room": r.id, "phase": r.phase, "host": r.host,
		"mode": mode, "map": mapName, "players": players})
}

func (r *room) runTicks() int64 { return int64(r.cfg.runLength.Seconds() * tickRate) }

func (r *room) runJSON(p *player) []byte {
	var loadouts []map[string]any
	for _, o := range r.players {
		if o != nil {
			loadouts = append(loadouts, o.loadoutJSON())
		}
	}
	msg := map[string]any{"t": "run", "tick": r.tick, "start": r.start, "end": r.end,
		"targets": r.targets, "loadouts": loadouts, "st": p.statsJSON(),
		"you": map[string]any{"x": p.x, "y": p.y, "z": p.z, "yaw": p.yaw, "pitch": p.pitch, "ack": p.ackSeq,
			"fall": p.fall, "hp": p.hp, "mags": p.mags}}
	if s := r.survival; s != nil {
		msg["land"] = map[string]any{"map": s.name, "seed": s.seed, "zone": s.radius}
		msg["targets"] = []*target{}
	}
	if r.quest != nil {
		msg["quest"], msg["targets"] = r.questJSON(), []*target{}
		you := msg["you"].(map[string]any)
		you["vy"], you["air"], you["safe"] = p.vy, p.air, [3]float64{p.safe.x, p.safe.y, p.safe.z}
	}
	return mustJSON(msg)
}

// begin starts a run. checkpoint restarts a quest at its saved clearing checkpoint.
func (r *room) begin(mapName string, checkpoint bool) {
	r.phase = "playing"
	r.start, r.end = r.tick+1, r.tick+1+r.runTicks()
	r.targets, r.spawned, r.spawnAt = nil, nil, r.start+21
	r.perf = perf{began: time.Now()}
	r.survival, r.quest = nil, nil
	if !checkpoint {
		r.checkpoint = ""
	}
	if mapName == "warden" {
		r.quest = &quest{}
	} else if mapName != "orbital" {
		seed := r.cfg.mapSeed
		if seed == 0 {
			seed = r.rng.Uint32()
		}
		r.survival = newSurvival(mapName, seed)
	}
	online := 0
	for _, p := range r.players {
		if p != nil {
			p.resetRun(r.start)
			if p.conn != nil {
				if r.survival != nil {
					p.contender = true
					r.survival.spawn(p, p.seat)
				}
				if r.quest != nil {
					p.contender = true
					questSpawn(p, checkpoint)
				}
				online++
			}
		}
	}
	if r.quest != nil {
		r.quest = newQuest(online, checkpoint)
	} else if r.survival == nil {
		for range 3 + online {
			r.spawnTarget()
		}
	}
	r.spawned = nil
	r.broadcastRoom()
	for _, p := range r.players {
		if p != nil && p.conn != nil {
			p.conn.send(r.runJSON(p))
		}
	}
}

func (r *room) finish() {
	r.phase = "results"
	rows := []map[string]any{}
	for _, p := range r.players {
		if p != nil && (!r.squad() || p.contender) {
			rows = append(rows, map[string]any{"seat": p.seat, "callsign": callsigns[p.seat], "score": p.score,
				"accuracy": p.accuracy(), "kills": p.kills, "bullseyes": p.bullseyes, "bestCombo": p.bestCombo,
				"rank": rank(p.score, p.accuracy())})
		}
	}
	elapsed := time.Since(r.perf.began).Seconds()
	tickMs := map[string]any{"ticks": r.perf.ticks, "hz": math.Round(float64(r.perf.ticks)/elapsed*10) / 10,
		"avgMs": float64(r.perf.total.Microseconds()) / float64(max(1, r.perf.ticks)) / 1000,
		"maxMs": float64(r.perf.top.Microseconds()) / 1000}
	result := map[string]any{"t": "results", "players": rows, "server": tickMs}
	if r.survival != nil {
		result["winner"], result["map"] = r.survival.winner, r.survival.name
	}
	if r.quest != nil {
		result["map"] = "warden"
		result["quest"] = map[string]any{"outcome": r.quest.outcome, "checkpoint": r.checkpoint}
	}
	r.results = mustJSON(result)
	r.targets, r.spawned = nil, nil
	r.broadcastRoom()
	for _, p := range r.players {
		if p != nil && p.conn != nil {
			p.conn.send(r.results)
		}
	}
}

func (r *room) loop(g *registry) {
	ticker := time.NewTicker(time.Second / tickRate)
	defer ticker.Stop()
	r.clock(g, ticker.C, time.Now())
}

// clock steps once per tick. A ticker drops ticks while the process stalls, so it replays up to a
// second of them: clients stamp shots and reloads against a tick count that keeps wall time.
func (r *room) clock(g *registry, ticks <-chan time.Time, start time.Time) {
	const period = time.Second / tickRate
	next := start.Add(period)
	for now := range ticks {
		if now.Sub(next) > time.Second {
			next = now.Add(-time.Second)
			r.epoch++ // the dropped time is gone: snapshots tell clients to re-anchor their clocks
		}
		for now.Sub(next) > -period/2 {
			next = next.Add(period)
			if !r.step(now) {
				g.remove(r, now)
				return
			}
		}
	}
}

// step runs one fixed tick. It returns false once the room has expired.
func (r *room) step(now time.Time) bool {
	began := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tick++
	changed := false
	anyOnline := false
	for i, p := range r.players {
		if p == nil {
			continue
		}
		if p.conn != nil {
			anyOnline = true
		} else if now.Sub(p.offline) > r.cfg.seatGrace {
			if r.phase == "playing" && r.squad() && p.contender {
				p.hp, p.tokenHash = 0, [32]byte{}
			} else {
				r.players[i], changed = nil, true
			}
		}
	}
	if changed {
		r.electHost()
		r.broadcastRoom()
	}
	if anyOnline {
		r.lastOnline = now
	} else if now.Sub(r.lastOnline) > r.cfg.emptyTTL {
		r.closed = true
		return false
	}
	for _, p := range r.players {
		if p != nil {
			r.applyInputs(p)
		}
	}
	if r.phase == "playing" {
		if r.survival != nil {
			r.stepSurvival()
		} else if r.quest != nil {
			r.stepQuest()
		} else {
			r.stepRun()
		}
		if len(r.spawned) > 0 {
			r.broadcast(map[string]any{"t": "spawn", "targets": r.spawned})
			r.spawned = nil
		}
	}
	r.snapshot()
	if r.phase == "playing" {
		d := time.Since(began)
		r.perf.ticks++
		r.perf.total += d
		r.perf.top = max(r.perf.top, d)
	}
	return true
}

func (r *room) applyInputs(p *player) {
	// shortcut: at most 3 queued inputs apply per tick (jitter catch-up); tune the allowance with internet RTT data.
	p.credit = min(p.credit+1, 3)
	for p.credit > 0 && len(p.queue) > 0 {
		in := p.queue[0]
		p.queue = p.queue[1:]
		p.credit--
		p.keys, p.yaw, p.pitch = in.keys, in.yaw, in.pitch
		p.lastInput = r.tick
		if r.quest != nil {
			p.moved = r.phase == "playing" && p.hp > 0 && r.questMove(p, in.keys, in.yaw)
		} else if r.survival == nil {
			p.moved = r.phase == "playing" && move(&p.x, &p.z, in.keys&15, in.yaw)
		}
		p.ackSeq = in.seq
		p.record()
	}
	if r.squad() && r.tick-p.lastInput > 6 {
		p.keys = 0
		if r.quest != nil && r.phase == "playing" && p.hp > 0 {
			r.questMove(p, 0, p.yaw) // gravity keeps acting on a silent client
			p.record()
		}
	}
}

func (r *room) snapshot() {
	var rows [][6]float64
	var bodies [][5]float64
	for _, p := range r.players {
		if p != nil && (p.conn != nil || r.squad() && p.contender) {
			flags := 0.0
			if p.moved {
				flags += 1
			}
			if p.keys&16 != 0 {
				flags += 2
			}
			if r.tick-p.firedTick < 6 {
				flags += 4
			}
			rows = append(rows, [6]float64{float64(p.seat), p.x, p.z,
				math.Round(p.yaw*1e4) / 1e4, math.Round(p.pitch*1e4) / 1e4, flags})
			if r.survival != nil {
				braked := 0.0
				if p.braked {
					braked = 1
				}
				bodies = append(bodies, [5]float64{float64(p.seat), math.Round(p.y), math.Round(p.fall), math.Ceil(p.hp), braked})
			}
			if r.quest != nil {
				// Exact y and vy let the owner replay its unacknowledged inputs without drift.
				bodies = append(bodies, [5]float64{float64(p.seat), p.y, p.vy, math.Ceil(p.hp), float64(p.air)})
			}
		}
	}
	list := mustJSON(rows)
	for _, p := range r.players {
		if p != nil && p.conn != nil && p.udp {
			msg := map[string]any{"k": r.tick, "a": p.ackSeq, "p": json.RawMessage(list)}
			if r.epoch != 0 {
				msg["e"] = r.epoch
			}
			if r.survival != nil {
				msg["v"], msg["zone"] = bodies, math.Round(r.survival.radius)
			}
			if r.quest != nil {
				msg["v"], msg["q"], msg["s"] = bodies, r.questRow(), [3]float64{p.safe.x, p.safe.y, p.safe.z}
			}
			p.conn.sendDatagram(mustJSON(msg))
		}
	}
}

// datagram queues movement and aim. Format: {"s":seq,"i":[[keys,yaw,pitch],...]} newest first.
func (r *room) datagram(c *client, data []byte) {
	var msg struct {
		S uint32       `json:"s"`
		I [][3]float64 `json:"i"`
	}
	if len(data) > 512 || json.Unmarshal(data, &msg) != nil || len(msg.I) == 0 || len(msg.I) > 3 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	maxKeys := 31.0
	if r.squad() {
		maxKeys += brakeKey // brake in survival, jump in a quest
	}
	var ins []input
	for k, v := range msg.I {
		keys, yaw, pitch := v[0], v[1], v[2]
		if keys != math.Trunc(keys) || keys < 0 || keys > maxKeys || !(math.Abs(yaw) <= 1e4) ||
			!(pitch >= -0.7 && pitch <= 0.7) {
			return
		}
		if uint32(k) < msg.S {
			ins = append(ins, input{msg.S - uint32(k), uint8(keys), yaw, pitch})
		}
	}
	p := r.seatOf(c)
	if p == nil || msg.S <= p.recvSeq {
		return // stale, duplicate or reordered datagram
	}
	if !p.udp {
		p.udp = true
		r.broadcastRoom()
	}
	for k := len(ins) - 1; k >= 0; k-- {
		if ins[k].seq > p.recvSeq {
			p.queue = append(p.queue, ins[k])
		}
	}
	p.recvSeq = msg.S
	if len(p.queue) > inputQueue {
		p.queue = p.queue[len(p.queue)-inputQueue:]
	}
}

func (r *room) seatOf(c *client) *player {
	for _, p := range r.players {
		if p != nil && p.conn == c {
			return p
		}
	}
	return nil
}

type action struct {
	T          string     `json:"t"`
	Mode       string     `json:"mode"`
	Map        string     `json:"map"`
	ID         int        `json:"id"`
	Tick       float64    `json:"tick"`
	Seq        uint32     `json:"seq"`
	W          string     `json:"w"`
	D          [3]float64 `json:"d"`
	Power      *float64   `json:"power"`
	Slot       int        `json:"slot"`
	Station    string     `json:"station"`
	Checkpoint bool       `json:"checkpoint"`
}

// act applies one reliable client message. It returns false when the client leaves.
func (r *room) act(c *client, a action, now time.Time) bool {
	if a.T == "leave" {
		r.detach(c, true, now)
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.seatOf(c)
	if p == nil {
		return false
	}
	why := ""
	switch {
	case a.T == "start":
		switch {
		case p.seat != r.host:
			why = "host"
		case !(a.Mode == "range" && a.Map == "orbital" ||
			a.Mode == "survival" && (a.Map == "forest" || a.Map == "future-forest") ||
			a.Mode == "quest" && a.Map == "warden"):
			why = "mode"
		case r.phase == "playing":
			why = "phase"
		case a.Mode == "survival" && !r.readyForSurvival(), a.Mode == "quest" && !r.readyForQuest():
			why = "players"
		default:
			// Only a checkpoint the server saved can be retried.
			r.begin(a.Map, a.Mode == "quest" && a.Checkpoint && r.checkpoint == "clearing")
		}
	case r.phase != "playing":
		why = "phase"
	case r.survival != nil && (p.hp <= 0 || r.survival.resultAt != 0):
		why = "phase"
	case r.quest != nil && (p.hp <= 0 || r.quest.resultAt != 0):
		why = "phase"
	case a.T == "interact":
		why = r.interact(p)
	case a.T == "fire":
		power := 0.0
		if a.Power != nil {
			power = *a.Power
		}
		var shot map[string]any
		shot, why = r.fire(p, fireAction{a.ID, a.Tick, a.Seq, a.W, vec{a.D[0], a.D[1], a.D[2]}, power, a.Power != nil})
		if shot != nil {
			r.broadcast(shot)
		}
	case a.T == "reload":
		why = r.reload(p, a.Tick)
	case a.T == "pickup":
		if why = r.pickup(p, a.Station, a.Slot); why == "" {
			r.broadcast(p.loadoutJSON())
		}
	case a.T == "switch":
		if why = r.switchTo(p, a.Slot); why == "" {
			r.broadcast(p.loadoutJSON())
		}
	default:
		why = "type"
	}
	if why != "" {
		rej := map[string]any{"t": "reject", "what": a.T, "id": a.ID, "w": a.W, "why": why}
		if a.T == "reload" {
			rej["w"], rej["mag"] = p.current, p.mags[p.current] // the client must not refill a refused reload
		}
		c.send(mustJSON(rej))
		if why != "phase" && why != "host" {
			log.Printf("room %s seat %d: rejected %s (%s)", r.id, p.seat, a.T, why)
		}
		// Re-sync the authoritative loadout so the client cannot drift after a refusal.
		if a.T == "pickup" || a.T == "switch" || why == "weapon" {
			fix := p.loadoutJSON()
			fix["fix"] = true
			c.send(mustJSON(fix))
		}
	}
	return true
}
