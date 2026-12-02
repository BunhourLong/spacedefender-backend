package main

import "math"

const (
	forestEdge   = 3840
	forestChunk  = 480
	glideSpeed   = 420.0
	dropAltitude = 1800.0
	brakeSpeed   = 110.0
	brakeKey     = 32
	brakeRange   = 240.0
)

type survival struct {
	name         string
	seed         uint32
	campX, campZ float64
	stations     []station
	radius       float64
	winner       int
	resultAt     int64
}

// The map hash, landmark offsets, height samples and triangle split also live
// in js/forest.js so both browsers build the same terrain from the room seed.
func forestHash(seed uint32, x, z int) uint32 {
	n := seed ^ uint32(x)*0x9e3779b1 ^ uint32(z)*0x85ebca77
	n = (n ^ (n >> 16)) * 0x7feb352d
	n = (n ^ (n >> 15)) * 0x846ca68b
	return n ^ (n >> 16)
}

func newSurvival(name string, seed uint32) *survival {
	x := float64(int(forestHash(seed, 0, 1)%3)-1) * forestChunk
	z := float64(int(forestHash(seed, 1, 0)%3)-1) * forestChunk
	return &survival{name: name, seed: seed, campX: x, campZ: z,
		radius: math.Hypot(forestEdge+math.Abs(x), forestEdge+math.Abs(z)), winner: -1, stations: []station{
			{"ternburst", x - 110, z}, {"shotgun", x + 110, z}, {"slipfin", x, z + 150},
			{"sniper", x + 1920, z + 480}, {"kilnwheel", x - 1920, z + 480},
			{"parallax", x, z - 1920},
		},
	}
}

func (s *survival) vertex(i, j int) float64 {
	x, z := float64(i*forestChunk)-s.campX, float64(j*forestChunk)-s.campZ
	if x*x+z*z <= 1500*1500 {
		return floorY
	}
	rough := float64(forestHash(s.seed, i, j)%71) - 35
	if s.name == "future-forest" {
		if math.Abs(x-1920) <= forestChunk && math.Abs(z-480) <= forestChunk {
			return floorY + 310
		}
		if math.Abs(x+1920) <= forestChunk && math.Abs(z-480) <= forestChunk {
			return floorY + 205
		}
		return floorY + rough
	}
	bend := float64(int(forestHash(s.seed, 0, j)%3)-1) * 240
	channel := math.Abs(x + 1920 - bend)
	return floorY + rough - 370*max(0, 1-channel/forestChunk)
}

func (s *survival) ground(x, z float64) float64 {
	i, j := int(math.Floor(x/forestChunk)), int(math.Floor(z/forestChunk))
	u, v := x/forestChunk-float64(i), z/forestChunk-float64(j)
	a, d := s.vertex(i, j), s.vertex(i+1, j+1)
	if v <= u {
		return a + (s.vertex(i+1, j)-a)*(u-v) + (d-a)*v
	}
	return a + (s.vertex(i, j+1)-a)*(v-u) + (d-a)*u
}

func (s *survival) spawn(p *player, index int) {
	// Use the pad assigned to the player's seat.
	angle := float64(forestHash(s.seed, 0, 0))/4294967296*2*math.Pi + float64(index)*2*math.Pi/maxSeats
	p.x, p.z = s.campX+630*math.Sin(angle), s.campZ+630*math.Cos(angle)
	p.y, p.fall, p.hp = s.ground(p.x, p.z)-floorY+dropAltitude, 140, 100
	p.yaw = math.Atan2(s.campX-p.x, s.campZ-p.z)
	p.pitch = -0.23
	p.record()
}

func (r *room) readyForSurvival() bool {
	online := 0
	for _, p := range r.players {
		if p != nil && p.conn != nil {
			if !p.udp {
				return false
			}
			online++
		}
	}
	return online >= 2
}

func (r *room) stepSurvival() {
	s := r.survival
	if s.resultAt != 0 {
		if r.tick >= s.resultAt {
			r.finish()
		}
		return
	}
	progress := float64(r.tick-r.start) / float64(r.end-r.start)
	startRadius := math.Hypot(forestEdge+math.Abs(s.campX), forestEdge+math.Abs(s.campZ))
	s.radius = lerp(startRadius, 0, min(max((progress-0.4)/0.6, 0), 1))
	for _, p := range r.players {
		if p != nil {
			p.braked = false
		}
	}
	for i, p := range r.players {
		if p == nil || p.hp <= 0 || p.fall == 0 || p.conn == nil {
			continue
		}
		for _, other := range r.players[i+1:] {
			if other == nil || other.hp <= 0 || other.fall == 0 || other.conn == nil ||
				(p.keys|other.keys)&brakeKey == 0 {
				continue
			}
			if math.Hypot(p.x-other.x, p.z-other.z) <= brakeRange && math.Abs(p.y-other.y) <= 220 {
				p.braked, other.braked = true, true
			}
		}
	}
	for _, p := range r.players {
		if p == nil || p.hp <= 0 {
			continue
		}
		p.finishReload(float64(r.tick))
		speed := walkSpeed
		if p.fall > 0 {
			speed = glideSpeed
		}
		p.moved = moveWithin(&p.x, &p.z, p.keys, p.yaw, speed, func(x, z float64) bool {
			return math.Abs(x) <= forestEdge-playerRadius && math.Abs(z) <= forestEdge-playerRadius
		})
		ground := s.ground(p.x, p.z) - floorY
		if p.fall > 0 {
			p.fall = min(p.fall+230*tickDT, 450)
			if p.braked {
				p.fall = min(p.fall, brakeSpeed)
			}
			p.y -= p.fall * tickDT
		}
		if p.fall == 0 || p.y <= ground {
			p.y, p.fall, p.braked = ground, 0, false
		}
		p.record() // Gravity advances even when no new input arrives.
		distance := math.Hypot(p.x-s.campX, p.z-s.campZ)
		if distance > s.radius {
			p.hp = max(0, p.hp-16*tickDT)
		}
	}
	r.checkSurvivor()
}

func (r *room) checkSurvivor() {
	s := r.survival
	var alive []*player
	for _, p := range r.players {
		if p != nil && p.hp > 0 {
			alive = append(alive, p)
		}
	}
	if len(alive) == 1 {
		s.winner, s.resultAt = alive[0].seat, r.tick+45
	} else if len(alive) == 0 {
		s.winner, s.resultAt = -1, r.tick+45
	}
}

func (r *room) survivalTarget(shooter *player, origin, ray vec) (*player, float64) {
	var victim *player
	closest := 3100.0
	for _, p := range r.players {
		if p != nil && p != shooter && p.hp > 0 {
			if d := survivalHit(origin, ray, p); d < closest {
				victim, closest = p, d
			}
		}
	}
	if victim != nil && !r.survival.clearShot(origin, ray, closest) {
		victim = nil
	}
	return victim, closest
}

func (s *survival) clearShot(o, ray vec, distance float64) bool {
	// shortcut: sample the 480-unit terrain triangles every 40 units. Use exact
	// ray/triangle intersections if smaller cover becomes part of the terrain mesh.
	for d := min(40.0, distance); d <= distance; d = min(d+40, distance) {
		v := o.add(ray.mul(d))
		if v.y <= s.ground(v.x, v.z) {
			return false
		}
		if d == distance {
			break
		}
	}
	return true
}

func survivalHit(o, ray vec, p *player) float64 {
	fx, fz := o.x-p.x, o.z-p.z
	a := ray.x*ray.x + ray.z*ray.z
	b := fx*ray.x + fz*ray.z
	c := fx*fx + fz*fz - soldierRadius*soldierRadius
	if a > 1e-9 {
		if disc := b*b - a*c; disc < 0 {
			return math.Inf(1)
		} else {
			root := math.Sqrt(disc)
			enter, leave := (-b-root)/a, (-b+root)/a
			return insideBody(o, ray, p.y, enter, leave)
		}
	}
	if c > 0 {
		return math.Inf(1)
	}
	return insideBody(o, ray, p.y, 0, math.Inf(1))
}

func insideBody(o, ray vec, eye, enter, leave float64) float64 {
	if math.Abs(ray.y) < 1e-9 {
		if o.y < eye+floorY || o.y > eye+soldierTop {
			return math.Inf(1)
		}
	} else {
		a, b := (eye+floorY-o.y)/ray.y, (eye+soldierTop-o.y)/ray.y
		enter, leave = max(enter, min(a, b)), min(leave, max(a, b))
	}
	enter = max(enter, 1)
	if enter > leave {
		return math.Inf(1)
	}
	return enter
}
