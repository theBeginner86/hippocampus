//  Copyright 2024 Pranav Singh
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.

// Package benchutil holds helpers shared by the benchmark tools.
package benchutil

import (
	"math"
	"math/rand"
)

// Zipf is the Gray et al. generator used by YCSB; valid for theta in [0,1).
// Item 0 is the most popular. theta=0 degenerates to uniform.
type Zipf struct {
	n                        int
	theta, alpha, zetan, eta float64
	half                     float64
}

func NewZipf(n int, theta float64) *Zipf {
	z := &Zipf{n: n, theta: theta}
	if theta <= 0 {
		return z
	}
	for i := 1; i <= n; i++ {
		z.zetan += 1 / math.Pow(float64(i), theta)
	}
	zeta2 := 1 + 1/math.Pow(2, theta)
	z.alpha = 1 / (1 - theta)
	z.eta = (1 - math.Pow(2/float64(n), 1-theta)) / (1 - zeta2/z.zetan)
	z.half = 1 + math.Pow(0.5, theta)
	return z
}

func (z *Zipf) Next(r *rand.Rand) int {
	if z.theta <= 0 {
		return r.Intn(z.n)
	}
	u := r.Float64()
	uz := u * z.zetan
	switch {
	case uz < 1:
		return 0
	case uz < z.half:
		return 1
	}
	v := int(float64(z.n) * math.Pow(z.eta*u-z.eta+1, z.alpha))
	if v >= z.n {
		v = z.n - 1
	}
	return v
}
