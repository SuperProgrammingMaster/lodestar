package physics

import (
	"math"

	"github.com/go-gl/mathgl/mgl64"
)

// Look is the unit look vector for Bedrock angles (yaw 0 = +Z, 90 = -X; pitch > 0 looks down).
func Look(yawDeg, pitchDeg float64) mgl64.Vec3 {
	y, p := mgl64.DegToRad(yawDeg), mgl64.DegToRad(pitchDeg)
	return mgl64.Vec3{-math.Sin(y) * math.Cos(p), -math.Sin(p), math.Cos(y) * math.Cos(p)}
}

// Glide advances a player gliding with an elytra by one tick (the vanilla elytra formula). boost is
// true while a firework rocket pushes the player along the look direction.
func (c Config) Glide(w World, s State, yawDeg, pitchDeg float64, boost bool) State {
	s.Jumped, s.Sneaking, s.Sprinting = false, false, false
	box := c.BBox(s.Pos, false)
	s.InWater, s.InLava, s.InWeb, s.OnLadder = c.touching(w, box)

	look := Look(yawDeg, pitchDeg)
	pitch := mgl64.DegToRad(pitchDeg)
	horizLook := math.Hypot(look[0], look[2])
	v := s.Vel
	horizVel := math.Hypot(v[0], v[2])
	cosP := math.Cos(pitch)
	cosP2 := cosP * cosP // look is a unit vector, so min(1, len/0.4) = 1
	v[1] += c.Gravity * (-1 + cosP2*0.75)
	if v[1] < 0 && horizLook > 0 {
		lift := v[1] * -0.1 * cosP2
		v = v.Add(mgl64.Vec3{look[0] * lift / horizLook, lift, look[2] * lift / horizLook})
	}
	if pitch < 0 && horizLook > 0 {
		climb := horizVel * -math.Sin(pitch) * 0.04
		v = v.Add(mgl64.Vec3{-look[0] * climb / horizLook, climb * 3.2, -look[2] * climb / horizLook})
	}
	if horizLook > 0 {
		v[0] += (look[0]/horizLook*horizVel - v[0]) * 0.1
		v[2] += (look[2]/horizLook*horizVel - v[2]) * 0.1
	}
	if boost {
		v = v.Add(look.Mul(0.1).Add(look.Mul(1.5).Sub(v).Mul(0.5)))
	}
	v = mgl64.Vec3{v[0] * 0.99, v[1] * 0.98, v[2] * 0.99}
	s.Vel = v
	c.move(w, &s)
	return s
}
