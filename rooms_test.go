package main

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func testRegistry() *registry {
	g := newRegistry(config{seatGrace: 10 * time.Second, emptyTTL: 20 * time.Second, runLength: 20 * time.Second})
	g.run = func(*room) {}
	return g
}

func newClient() *client {
	return &client{reliable: make(chan []byte, 4096), datagram: make(chan []byte, 4096), kick: func(string) {}}
}

// messages drains a client's reliable queue and returns messages of one type.
func messages(c *client, kind string) []map[string]any {
	var out []map[string]any
	for {
		select {
		case b := <-c.reliable:
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				panic(err)
			}
			if kind == "" || m["t"] == kind {
				out = append(out, m)
			}
		default:
			return out
		}
	}
}

func mustRoom(t *testing.T, g *registry, id string) *room {
	t.Helper()
	r, err := g.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func seated(r *room) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.players {
		if p != nil {
			n++
		}
	}
	return n
}

func TestAdmissionFillsFiveSeatsThenReportsFull(t *testing.T) {
	g := testRegistry()
	host, err := g.create(t0)
	if err != nil || host.Seat != 0 || len(host.Room) != roomIDLength || host.Token == "" {
		t.Fatalf("create = %+v, %v", host, err)
	}
	for want := 1; want < maxSeats; want++ {
		a, err := g.join(host.Room, "", t0)
		if err != nil || a.Seat != want {
			t.Fatalf("join %d = %+v, %v", want, a, err)
		}
	}
	if _, err := g.join(host.Room, "", t0); !errors.Is(err, errFull) {
		t.Fatalf("sixth join: got %v, want full", err)
	}
	if _, err := g.join("AAAAAA", "", t0); !errors.Is(err, errUnknown) {
		t.Fatalf("unknown room: got %v", err)
	}
	for _, bad := range []string{"", "abc", "AAAAA0", "AAAAAAA", "AAAA1A"} {
		if _, err := g.join(bad, "", t0); !errors.Is(err, errUnknown) {
			t.Fatalf("malformed id %q: got %v", bad, err)
		}
	}
	if r := mustRoom(t, g, host.Room); r.host != 0 || seated(r) != maxSeats {
		t.Fatalf("host %d seated %d", r.host, seated(r))
	}
}

func TestSimultaneousJoinsForTheLastSeatAdmitExactlyOne(t *testing.T) {
	for round := range 50 {
		g := testRegistry()
		host, _ := g.create(t0)
		for range maxSeats - 2 {
			if _, err := g.join(host.Room, "", t0); err != nil {
				t.Fatal(err)
			}
		}
		const racers = 32
		release := make(chan struct{})
		results := make(chan error, racers)
		var ready sync.WaitGroup
		ready.Add(racers)
		for range racers {
			go func() {
				ready.Done()
				<-release
				_, err := g.join(host.Room, "", t0)
				results <- err
			}()
		}
		ready.Wait()
		close(release)
		won, full := 0, 0
		for range racers {
			switch err := <-results; {
			case err == nil:
				won++
			case errors.Is(err, errFull):
				full++
			default:
				t.Fatalf("round %d: unexpected %v", round, err)
			}
		}
		if won != 1 || full != racers-1 {
			t.Fatalf("round %d: %d admitted, %d full; want exactly one admitted", round, won, full)
		}
		if n := seated(mustRoom(t, g, host.Room)); n != maxSeats {
			t.Fatalf("round %d: %d seats taken, want %d", round, n, maxSeats)
		}
	}
}

func TestReconnectTokenKeepsSeatAndScoreUntilGraceEnds(t *testing.T) {
	g := testRegistry()
	host, _ := g.create(t0)
	guest, _ := g.join(host.Room, "", t0)
	r := mustRoom(t, g, host.Room)
	hc, c1 := newClient(), newClient()
	if _, err := r.attach(host.Token, hc, t0); err != nil {
		t.Fatal(err)
	}
	if seat, err := r.attach(guest.Token, c1, t0); err != nil || seat != 1 {
		t.Fatalf("attach = %d, %v", seat, err)
	}
	if _, err := r.attach("not-a-token", newClient(), t0); !errors.Is(err, errUnknown) {
		t.Fatalf("forged token attached: %v", err)
	}
	r.players[1].score = 740
	r.detach(c1, false, t0)

	again, err := g.join(host.Room, guest.Token, t0.Add(5*time.Second))
	if err != nil || again.Seat != 1 || again.Token != guest.Token {
		t.Fatalf("rejoin = %+v, %v", again, err)
	}
	c2 := newClient()
	if seat, err := r.attach(guest.Token, c2, t0.Add(5*time.Second)); err != nil || seat != 1 || r.players[1].score != 740 {
		t.Fatalf("reattach seat %d score %d err %v", seat, r.players[1].score, err)
	}

	// A reloaded page numbers its datagrams from 1 again and must still be heard.
	r.datagram(c2, dgram(500, [3]float64{0, 0, 0}))
	c3 := newClient()
	if _, err := r.attach(guest.Token, c3, t0.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	r.datagram(c3, dgram(1, [3]float64{0, 0, 0}))
	if p := r.players[1]; !p.udp || p.recvSeq != 1 || p.score != 740 {
		t.Fatalf("new session after reload: udp %v seq %d score %d", p.udp, p.recvSeq, p.score)
	}

	r.detach(c3, false, t0.Add(6*time.Second))
	r.step(t0.Add(15 * time.Second))
	if r.players[1] == nil {
		t.Fatal("seat released before the grace period ended")
	}
	r.step(t0.Add(17 * time.Second))
	if r.players[1] != nil {
		t.Fatal("seat kept after the grace period")
	}
	fresh, err := g.join(host.Room, guest.Token, t0.Add(18*time.Second))
	if err != nil || fresh.Token == guest.Token {
		t.Fatalf("expired token should get a fresh seat: %+v, %v", fresh, err)
	}
}

func TestHostTransfersWhenTheHostLeavesOrDisconnects(t *testing.T) {
	g := testRegistry()
	host, _ := g.create(t0)
	r := mustRoom(t, g, host.Room)
	clients := []*client{newClient(), newClient(), newClient()}
	tokens := []string{host.Token}
	for range 2 {
		a, _ := g.join(host.Room, "", t0)
		tokens = append(tokens, a.Token)
	}
	for i, c := range clients {
		if _, err := r.attach(tokens[i], c, t0); err != nil {
			t.Fatal(err)
		}
	}
	r.detach(clients[0], false, t0)
	if r.host != 1 {
		t.Fatalf("host after disconnect = %d, want 1", r.host)
	}
	if r.act(clients[0], action{T: "start", Mode: "range", Map: "orbital"}, t0); r.phase != "lobby" {
		t.Fatal("a detached former host started the run")
	}
	if _, err := r.attach(tokens[0], newClient(), t0); err != nil || r.host != 1 {
		t.Fatalf("returning player must not take host back: host %d err %v", r.host, err)
	}
	if r.act(clients[1], action{T: "leave"}, t0) || r.players[1] != nil || r.host == 1 {
		t.Fatalf("leave: seat %v host %d", r.players[1], r.host)
	}
	rooms := messages(clients[2], "room")
	if last := rooms[len(rooms)-1]; last["host"] != float64(r.host) {
		t.Fatalf("guests were not told about the new host: %v", last)
	}
}

func TestEmptyRoomsExpireAndReportExpired(t *testing.T) {
	g := testRegistry()
	host, _ := g.create(t0)
	r := mustRoom(t, g, host.Room)
	c := newClient()
	if _, err := r.attach(host.Token, c, t0); err != nil {
		t.Fatal(err)
	}
	if !r.step(t0.Add(time.Minute)) {
		t.Fatal("room with a connected player expired")
	}
	r.detach(c, false, t0.Add(time.Minute))
	if !r.step(t0.Add(time.Minute + 19*time.Second)) {
		t.Fatal("room expired early")
	}
	if r.step(t0.Add(time.Minute + 21*time.Second)) {
		t.Fatal("empty room did not expire")
	}
	g.remove(r, t0.Add(time.Minute+21*time.Second))
	if _, err := g.join(host.Room, host.Token, t0.Add(2*time.Minute)); !errors.Is(err, errExpired) {
		t.Fatalf("join expired room: %v", err)
	}
	if _, err := r.admit("", t0); !errors.Is(err, errExpired) {
		t.Fatalf("closed room admitted a guest: %v", err)
	}
}

func TestRoomsAreCapped(t *testing.T) {
	g := testRegistry()
	for range maxRooms {
		if _, err := g.create(t0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.create(t0); !errors.Is(err, errBusy) {
		t.Fatalf("room %d: %v", maxRooms+1, err)
	}
}

// playing seats n attached players in a started run.
func playing(t *testing.T, n int) (*room, []*client) {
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
	if len(clients) > 1 {
		if r.act(clients[1], action{T: "start", Mode: "range", Map: "orbital"}, t0); r.phase != "lobby" {
			t.Fatal("a guest started the run")
		}
	}
	r.act(clients[0], action{T: "start", Mode: "range", Map: "orbital"}, t0)
	if r.phase != "playing" {
		t.Fatal("host could not start")
	}
	r.targets = nil
	for range dropTicks {
		r.step(t0)
	}
	return r, clients
}

func dgram(seq uint32, inputs ...[3]float64) []byte {
	b, _ := json.Marshal(map[string]any{"s": seq, "i": inputs})
	return b
}

func TestDatagramInputValidationAndMovementRate(t *testing.T) {
	r, cs := playing(t, 2)
	p := r.players[0]
	for _, bad := range [][]byte{
		[]byte(`{"s":1,"i":[[1,0,0]],"pad":"` + string(make([]byte, 600)) + `"}`),
		[]byte(`{"s":1,"i":[[1,0,0.9]]}`), // pitch out of range
		[]byte(`{"s":1,"i":[[32,0,0]]}`),  // unknown key bits
		[]byte(`{"s":1,"i":[[1.5,0,0]]}`), // fractional keys
		[]byte(`{"s":1,"i":[[1,1e9,0]]}`), // absurd yaw
		[]byte(`{"s":1,"i":[]}`),          // no inputs
		[]byte(`{"s":1,"i":[[1,0,0],[1,0,0],[1,0,0],[1,0,0]]}`),
		[]byte(`not json`),
	} {
		r.datagram(cs[0], bad)
	}
	if p.recvSeq != 0 || len(p.queue) != 0 {
		t.Fatalf("invalid datagrams were accepted: seq %d queue %d", p.recvSeq, len(p.queue))
	}

	z0 := p.z
	r.datagram(cs[0], dgram(3, [3]float64{1, 0, 0}, [3]float64{1, 0, 0}, [3]float64{1, 0, 0}))
	r.datagram(cs[0], dgram(2, [3]float64{1, 0, 0})) // reordered: older than what we have
	r.step(t0)
	if p.ackSeq != 3 || math.Abs(p.z-z0-3*walkSpeed*tickDT) > 1e-9 {
		t.Fatalf("ack %d moved %.2f; want 3 inputs applied once each", p.ackSeq, p.z-z0)
	}

	// A speed hack that sends far more inputs than ticks is held to the tick rate.
	z0 = p.z
	seq := uint32(3)
	for range 30 {
		seq += 3
		r.datagram(cs[0], dgram(seq, [3]float64{1, 0, 0}, [3]float64{1, 0, 0}, [3]float64{1, 0, 0}))
	}
	for range 10 {
		r.step(t0)
	}
	if moved := p.z - z0; moved > (inputQueue+3+10)*walkSpeed*tickDT {
		t.Fatalf("moved %.0f units in 10 ticks", moved)
	}
	snaps := 0
	for len(cs[1].datagram) > 0 {
		<-cs[1].datagram
		snaps++
	}
	if snaps != 0 {
		t.Fatalf("snapshots sent before the guest confirmed its datagram path: %d", snaps)
	}
}

func TestSnapshotsStayInsideTheRoom(t *testing.T) {
	a, ac := playing(t, 1)
	b, bc := playing(t, 1)
	a.datagram(ac[0], dgram(1, [3]float64{0, 0, 0}))
	b.datagram(bc[0], dgram(1, [3]float64{0, 0, 0}))
	for len(bc[0].datagram) > 0 {
		<-bc[0].datagram
	}
	messages(bc[0], "")
	a.players[0].score = 99
	a.step(t0)
	a.broadcast(map[string]any{"t": "probe"})
	if len(bc[0].datagram) != 0 || len(messages(bc[0], "probe")) != 0 {
		t.Fatal("room B received room A traffic")
	}
	var snap struct {
		K int64        `json:"k"`
		P [][6]float64 `json:"p"`
	}
	if err := json.Unmarshal(<-ac[0].datagram, &snap); err != nil || len(snap.P) != 1 {
		t.Fatalf("room A snapshot %+v %v", snap, err)
	}
}

func fire(r *room, c *client, a action) (map[string]any, string) {
	messages(c, "")
	a.T = "fire"
	r.act(c, a, t0)
	for _, m := range messages(c, "") {
		switch m["t"] {
		case "shot":
			return m, ""
		case "reject":
			return nil, m["why"].(string)
		}
	}
	return nil, "silent"
}

func TestFireValidationAndAuthoritativeScoring(t *testing.T) {
	r, cs := playing(t, 2)
	p := r.players[0]
	now := float64(r.tick)
	ahead := [3]float64{0, 0, 1}

	cases := []struct {
		name string
		a    action
		why  string
	}{
		{"weapon not equipped", action{W: "sniper", Tick: now, D: ahead}, "weapon"},
		{"stale tick", action{W: "handgun", Tick: now - fireWindow - 1, D: ahead}, "tick"},
		{"future tick", action{W: "handgun", Tick: now + 4, D: ahead}, "tick"},
		{"zero aim", action{W: "handgun", Tick: now, D: [3]float64{0, 0, 0}}, "aim"},
		{"huge aim", action{W: "handgun", Tick: now, D: [3]float64{0, 0, 5}}, "aim"},
	}
	for _, c := range cases {
		if _, why := fire(r, cs[0], c.a); why != c.why {
			t.Errorf("%s: got %q, want %q", c.name, why, c.why)
		}
	}

	// A bullseye disc straight ahead, outside cover: a centre hit kills and scores x2.
	r.targets = []*target{{ID: 77, Kind: 2, Spawn: r.tick - 1, X: p.x, Y: 0, Z: 1300, Life: 900, HP: 1}}
	shot, why := fire(r, cs[0], action{ID: 1, W: "handgun", Tick: now, Seq: p.ackSeq, D: ahead})
	if why != "" {
		t.Fatalf("valid shot rejected: %s", why)
	}
	kills := shot["kills"].([]any)
	if len(kills) != 1 || kills[0].([]any)[1] != 360.0 || p.score != 360 || p.bullseyes != 1 || len(r.targets) != 0 {
		t.Fatalf("shot %v score %d bullseyes %d", shot, p.score, p.bullseyes)
	}
	if len(messages(cs[1], "shot")) != 1 {
		t.Fatal("the other guest did not see the confirmed shot")
	}
	if _, why := fire(r, cs[0], action{W: "handgun", Tick: now, D: ahead}); why != "rate" {
		t.Fatalf("second shot in the same tick: %q, want rate", why)
	}
	if _, why := fire(r, cs[0], action{W: "handgun", Tick: now - 1, D: ahead}); why != "tick" {
		t.Fatalf("shot tagged earlier than the previous shot: %q", why)
	}

	// Empty the magazine; then only a reload makes the gun fire again.
	at := func(tick float64) action { r.tick = int64(tick); return action{W: "handgun", Tick: tick, D: ahead} }
	tick := now
	for range 11 {
		tick += 6
		if _, why := fire(r, cs[0], at(tick)); why != "" {
			t.Fatalf("shot at %v: %s", tick, why)
		}
	}
	if _, why := fire(r, cs[0], at(tick+6)); why != "empty" {
		t.Fatalf("13th round: %q", why)
	}
	r.act(cs[0], action{T: "reload", Tick: tick + 6}, t0)
	if _, why := fire(r, cs[0], at(tick+7)); why != "reloading" {
		t.Fatalf("shot mid-reload: %q", why)
	}
	if _, why := fire(r, cs[0], at(tick+40)); why != "" {
		t.Fatalf("shot after reload: %q", why)
	}
}

func TestCoverAndSoldiersBlockShots(t *testing.T) {
	r, cs := playing(t, 2)
	p, other := r.players[0], r.players[1]
	p.x, p.z, other.x, other.z = 0, 200, 500, 400
	p.record() // the shot origin is the authoritative position after the tagged input
	hits := func(y float64) int {
		r.tick += 8
		r.targets = []*target{{ID: 1, Kind: 0, Spawn: r.tick - 1, X: 0, Y: y, Z: 1300, Life: 900, HP: 60}}
		d := vec{0, y - r.eyeY(float64(r.tick)), 1100}.unit()
		shot, why := fire(r, cs[0], action{W: "handgun", Tick: float64(r.tick), Seq: p.ackSeq, D: [3]float64{d.x, d.y, d.z}})
		if why != "" {
			t.Fatalf("rejected: %s", why)
		}
		return len(shot["hits"].([]any))
	}
	if n := hits(-200); n != 0 {
		t.Fatal("shot passed through the centre cover")
	}
	if n := hits(0); n != 1 {
		t.Fatal("clear shot over the cover missed")
	}
	other.x = 0
	if n := hits(0); n != 0 {
		t.Fatal("shot passed through a soldier")
	}
	if got := soldierDistance(vec{0, 0, 0}, vec{0, 0, 1}, 0, 400, 0); math.Abs(got-(400-soldierRadius)) > 1e-9 {
		t.Fatalf("soldier hit volume starts at %.1f", got)
	}
	if got := soldierDistance(vec{0, 0, 0}, vec{0, 0.2, 1}.unit(), 0, 400, 0); !math.IsInf(got, 1) {
		t.Fatalf("a ray over the helmet hit at %.1f", got)
	}
}

func TestPickupAndSwitchAreValidated(t *testing.T) {
	r, cs := playing(t, 1)
	p := r.players[0]
	act := func(a action) string {
		messages(cs[0], "")
		r.act(cs[0], a, t0)
		for _, m := range messages(cs[0], "reject") {
			return m["why"].(string)
		}
		return ""
	}
	if why := act(action{T: "pickup", Station: "ternburst", Slot: 1}); why != "reach" {
		t.Fatalf("pickup from spawn: %q", why)
	}
	p.x, p.z = 0, 300
	for _, c := range []struct {
		a   action
		why string
	}{
		{action{T: "pickup", Station: "nope", Slot: 1}, "station"},
		{action{T: "pickup", Station: "ternburst", Slot: 0}, "slot"},
		{action{T: "pickup", Station: "ternburst", Slot: 3}, "slot"},
		{action{T: "switch", Slot: 2}, "slot"},
		{action{T: "dance"}, "type"},
		{action{T: "pickup", Station: "ternburst", Slot: 2}, ""},
		{action{T: "pickup", Station: "ternburst", Slot: 1}, "slot"},
		{action{T: "switch", Slot: 2}, ""},
	} {
		if why := act(c.a); why != c.why {
			t.Fatalf("%+v: got %q want %q", c.a, why, c.why)
		}
	}
	if p.current != "ternburst" || p.slots != [3]string{"handgun", "", "ternburst"} {
		t.Fatalf("loadout %v current %s", p.slots, p.current)
	}
}

func TestRunEndsWithIdenticalResultsAndCanReplay(t *testing.T) {
	r, cs := playing(t, 3)
	r.players[2].score = 4300
	for r.phase == "playing" {
		r.step(t0)
	}
	var first []byte
	for i, c := range cs {
		got := messages(c, "results")
		if len(got) != 1 {
			t.Fatalf("client %d got %d results", i, len(got))
		}
		b, _ := json.Marshal(got[0]["players"])
		if first == nil {
			first = b
		} else if string(b) != string(first) {
			t.Fatalf("results differ:\n%s\n%s", first, b)
		}
	}
	if want := `"rank":"B","score":4300`; !strings.Contains(string(first), want) {
		t.Fatalf("results %s missing %s", first, want)
	}
	r.act(cs[0], action{T: "start", Mode: "range", Map: "orbital"}, t0)
	if r.phase != "playing" || r.players[2].score != 0 {
		t.Fatal("replay did not reset the run")
	}
}

func TestReloadCancelsOnSwitchAndRefillsOnlyWhenDone(t *testing.T) {
	r, cs := playing(t, 1)
	p := r.players[0]
	p.x, p.z = -420, 300
	p.record()
	act := func(a action) {
		r.act(cs[0], a, t0)
		messages(cs[0], "")
	}
	act(action{T: "pickup", Station: "shotgun", Slot: 1})
	act(action{T: "switch", Slot: 1})
	t0 := float64(r.tick)
	shoot := func(w string, at float64) string {
		r.tick = int64(at)
		_, why := fire(r, cs[0], action{W: w, Tick: at, Seq: p.ackSeq, D: [3]float64{0, 0, 1}})
		return why
	}
	if why := shoot("shotgun", t0); why != "" {
		t.Fatal(why)
	}
	act(action{T: "reload", Tick: t0 + 2})
	act(action{T: "switch", Slot: 0})
	if why := shoot("handgun", t0+4); why != "" {
		t.Fatalf("handgun refused after switching away from a shotgun reload: %s", why)
	}
	act(action{T: "switch", Slot: 1})
	if why := shoot("shotgun", t0+40); why != "" || p.mags["shotgun"] != 4 {
		t.Fatalf("cancelled reload: %q, shotgun mag %d want 4", why, p.mags["shotgun"])
	}
	act(action{T: "reload", Tick: t0 + 42})
	if why := shoot("shotgun", t0+60); why != "reloading" {
		t.Fatalf("shot mid-reload: %q", why)
	}
	if why := shoot("shotgun", t0+100); why != "" || p.mags["shotgun"] != 5 {
		t.Fatalf("after reload: %q, mag %d want 5", why, p.mags["shotgun"])
	}
}

func TestRejoinGetsMagazinesAndInterruptsReload(t *testing.T) {
	r, _ := playing(t, 1)
	a, _ := r.admit("", t0)
	c := newClient()
	if _, err := r.attach(a.Token, c, t0); err != nil {
		t.Fatal(err)
	}
	guest := r.players[a.Seat]
	for i := range 2 {
		r.tick += 8
		if _, why := fire(r, c, action{W: "handgun", Tick: float64(r.tick), Seq: guest.ackSeq, D: [3]float64{0, 0, 1}}); why != "" {
			t.Fatalf("shot %d: %s", i, why)
		}
	}
	r.act(c, action{T: "reload", Tick: float64(r.tick)}, t0)
	r.detach(c, false, t0)
	c2 := newClient()
	if _, err := r.attach(a.Token, c2, t0); err != nil {
		t.Fatal(err)
	}
	var mags map[string]any
	for _, m := range messages(c2, "run") {
		you, _ := m["you"].(map[string]any)
		mags, _ = you["mags"].(map[string]any)
	}
	if mags["handgun"] != 10.0 {
		t.Fatalf("rejoin run message lacks the magazine: %v", mags)
	}
	r.tick += 8
	if _, why := fire(r, c2, action{W: "handgun", Tick: float64(r.tick), Seq: guest.ackSeq, D: [3]float64{0, 0, 1}}); why != "" || guest.mags["handgun"] != 9 {
		t.Fatalf("after rejoin: %q, mag %d want 9 (the interrupted reload must not refill)", why, guest.mags["handgun"])
	}
}

func TestInputsBeyondOnePerTickOnlyUseTheBurstAllowance(t *testing.T) {
	r, cs := playing(t, 1)
	p := r.players[0]
	z0, seq := p.z, uint32(0)
	const ticks = 10
	for range ticks {
		seq += 3
		r.datagram(cs[0], dgram(seq, [3]float64{1, 0, 0}, [3]float64{1, 0, 0}, [3]float64{1, 0, 0}))
		r.step(t0)
	}
	steps := (p.z - z0) / (walkSpeed * tickDT)
	if steps < ticks || steps > ticks+3 {
		t.Fatalf("%.1f movement steps in %d ticks of triple-rate input; want one per tick plus a burst of 2", steps, ticks)
	}
}

func TestShotOriginsComeOnlyFromRecentInputs(t *testing.T) {
	r, cs := playing(t, 1)
	p := r.players[0]
	for seq := uint32(1); seq <= 40; seq++ {
		r.datagram(cs[0], dgram(seq, [3]float64{1, 0, 0}))
		r.step(t0)
	}
	for _, c := range []struct {
		seq uint32
		why string
	}{{0, "seq"}, {p.ackSeq - 25, "seq"}, {p.ackSeq + 25, "seq"}, {p.ackSeq - 2, ""}, {p.ackSeq + 3, ""}} {
		r.tick += 8
		if _, why := fire(r, cs[0], action{W: "handgun", Tick: float64(r.tick), Seq: c.seq, D: [3]float64{0, 0, 1}}); why != c.why {
			t.Errorf("seq %d (ack %d): got %q want %q", c.seq, p.ackSeq, why, c.why)
		}
	}
}

func TestJoiningMidRunBroadcastsTheLoadout(t *testing.T) {
	r, cs := playing(t, 1)
	messages(cs[0], "")
	a, _ := r.admit("", t0)
	if _, err := r.attach(a.Token, newClient(), t0); err != nil {
		t.Fatal(err)
	}
	for _, m := range messages(cs[0], "loadout") {
		if m["seat"] == float64(a.Seat) && m["cur"] == "handgun" {
			return
		}
	}
	t.Fatal("existing players were not sent the new seat's loadout")
}
