package main

import (
	"encoding/json"
	"math"
	"testing"
)

func TestSurvivalDropsFiveDefendersAndClosesZone(t *testing.T) {
	g := testRegistry()
	g.cfg.mapSeed = 104729
	host, err := g.create(t0)
	if err != nil {
		t.Fatal(err)
	}
	r := mustRoom(t, g, host.Room)
	clients := make([]*client, 0, maxSeats)
	token := host.Token
	for i := range maxSeats {
		if i > 0 {
			a, err := g.join(host.Room, "", t0)
			if err != nil {
				t.Fatal(err)
			}
			token = a.Token
		}
		c := newClient()
		clients = append(clients, c)
		if _, err := r.attach(token, c, t0); err != nil {
			t.Fatal(err)
		}
	}
	start := action{T: "start", Mode: "survival", Map: "future-forest"}
	r.act(clients[0], start, t0)
	if r.phase != "lobby" {
		t.Fatal("survival started before players confirmed datagrams")
	}
	for _, c := range clients {
		r.datagram(c, dgram(1, [3]float64{0, 0, 0}))
	}
	r.act(clients[1], start, t0)
	if r.phase != "lobby" {
		t.Fatal("a guest started survival")
	}
	r.act(clients[0], start, t0)
	if r.phase != "playing" || r.survival.seed != g.cfg.mapSeed {
		t.Fatal("ready host could not start survival with a fixed seed")
	}
	for i, p := range r.players {
		if p.fall <= 0 || r.survival.ground(p.x, p.z) != floorY {
			t.Fatalf("seat %d did not spawn over a safe drop site", p.seat)
		}
		for _, other := range r.players[i+1:] {
			if math.Hypot(p.x-other.x, p.z-other.z) < 500 {
				t.Fatalf("seats %d and %d dropped too close", p.seat, other.seat)
			}
		}
	}
	r.step(t0)
	message := <-clients[0].datagram
	var snap struct {
		Bodies [][5]float64 `json:"v"`
		Zone   float64      `json:"zone"`
	}
	if err := json.Unmarshal(message, &snap); err != nil || len(snap.Bodies) != maxSeats || len(message) > 1100 {
		t.Fatalf("invalid five-player survival datagram (%d bytes): %s", len(message), message)
	}
	if snap.Zone != math.Round(r.survival.radius) {
		t.Fatalf("snapshot radius %f, authoritative radius %f", snap.Zone, r.survival.radius)
	}

	p := r.players[0]
	p.x, p.y, p.fall = forestEdge-playerRadius, 0, 0
	r.datagram(clients[0], dgram(2, [3]float64{8, 0, 0}))
	r.step(t0)
	if p.x != forestEdge-playerRadius {
		t.Fatalf("defender crossed world edge at x = %f", p.x)
	}

	r.tick = r.end
	r.step(t0)
	if r.survival.radius != 0 || r.survival.resultAt != 0 || r.phase != "playing" {
		t.Fatal("zone deadline ended play while several defenders were alive")
	}
	for _, p := range r.players {
		if p.hp >= 100 || p.hp <= 0 {
			t.Fatalf("the closed zone should damage living defenders gradually, seat %d HP %f", p.seat, p.hp)
		}
		p.hp = 0.1
	}
	r.step(t0)
	if r.survival.resultAt == 0 || r.survival.winner != -1 {
		t.Fatal("simultaneous elimination should resolve to a draw")
	}
}

func TestSurvivalDropsEachSeatAtItsOwnPadAcrossSeatGaps(t *testing.T) {
	g := testRegistry()
	g.cfg.mapSeed = 104729
	host, err := g.create(t0)
	if err != nil {
		t.Fatal(err)
	}
	r := mustRoom(t, g, host.Room)
	tokens := []string{host.Token}
	for range 2 {
		a, err := g.join(host.Room, "", t0)
		if err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, a.Token)
	}
	// Seat 1 stays offline, so seats 0 and 2 are online with a gap between them.
	var clients []*client
	for _, i := range []int{0, 2} {
		c := newClient()
		clients = append(clients, c)
		if _, err := r.attach(tokens[i], c, t0); err != nil {
			t.Fatal(err)
		}
		r.datagram(c, dgram(1, [3]float64{0, 0, 0}))
	}
	r.act(clients[0], action{T: "start", Mode: "survival", Map: "future-forest"}, t0)
	if r.phase != "playing" {
		t.Fatal("survival did not start")
	}
	s := r.survival
	for _, seat := range []int{0, 2} {
		p := r.players[seat]
		// Mirrors the client's marked drop pads: firstDrop + seat*TAU/5 at radius 630.
		angle := float64(forestHash(s.seed, 0, 0))/4294967296*2*math.Pi + float64(seat)*2*math.Pi/maxSeats
		x, z := s.campX+630*math.Sin(angle), s.campZ+630*math.Cos(angle)
		if math.Hypot(p.x-x, p.z-z) > 1e-6 {
			t.Fatalf("seat %d dropped at (%f, %f), want its pad at (%f, %f)", seat, p.x, p.z, x, z)
		}
	}
}
