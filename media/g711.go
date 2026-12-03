// Package media implements just enough RTP, G.711 and SDP to carry a
// two-way voice call between the sound card and a SIP peer.
package media

func linearToUlaw(pcm int16) byte {
	const bias, clip = 0x84, 32635
	s := int(pcm)
	sign := 0
	if s < 0 {
		s = -s
		sign = 0x80
	}
	if s > clip {
		s = clip
	}
	s += bias
	exp := 7
	for mask := 0x4000; s&mask == 0 && exp > 0; mask >>= 1 {
		exp--
	}
	mant := (s >> (exp + 3)) & 0x0F
	return ^byte(sign | exp<<4 | mant)
}

func ulawToLinear(u byte) int16 {
	u = ^u
	exp := int(u>>4) & 7
	mant := int(u & 0x0F)
	s := ((mant<<3)+0x84)<<exp - 0x84
	if u&0x80 != 0 {
		s = -s
	}
	return int16(s)
}

func linearToAlaw(pcm int16) byte {
	s := int(pcm)
	sign := 0x80
	if s < 0 {
		s = -s - 1
		sign = 0
	}
	var a int
	if s >= 256 {
		exp := 7
		for mask := 0x4000; s&mask == 0 && exp > 1; mask >>= 1 {
			exp--
		}
		a = exp<<4 | (s>>(exp+3))&0x0F
	} else {
		a = s >> 4
	}
	return byte(sign|a) ^ 0x55
}

func alawToLinear(a byte) int16 {
	a ^= 0x55
	exp := int(a>>4) & 7
	mant := int(a & 0x0F)
	var s int
	if exp == 0 {
		s = mant<<4 + 8
	} else {
		s = (mant<<4 + 0x108) << (exp - 1)
	}
	if a&0x80 == 0 {
		s = -s
	}
	return int16(s)
}
