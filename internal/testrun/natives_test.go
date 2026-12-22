package testrun

import (
	"fmt"
	"strconv"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// The native module Grid of testdata/natives (compiler plan 0030): a
// square grid, registered here as a native module's package would.
func init() {
	reasonr.RegisterNativeType("Grid.Square", func(s string) bool {
		x, y, ok := strings.Cut(s, ":")
		_, ex := strconv.Atoi(x)
		_, ey := strconv.Atoi(y)
		return ok && ex == nil && ey == nil
	})
	reasonr.RegisterNative("Grid.square", func(a *reasonr.Arena, v []reasonr.Value) (reasonr.Value, error) {
		side := v[2].Int()
		if side <= 0 {
			return reasonr.None, fmt.Errorf("grid: side %d", side)
		}
		return a.String(fmt.Sprintf("%d:%d", floorDiv(v[0].Int(), side), floorDiv(v[1].Int(), side))), nil
	})
	reasonr.RegisterNative("Grid.around", func(a *reasonr.Arena, v []reasonr.Value) (reasonr.Value, error) {
		var x, y int64
		if _, err := fmt.Sscanf(a.Text(v[0]), "%d:%d", &x, &y); err != nil {
			return reasonr.None, err
		}
		m := a.Mark()
		for dx := int64(-1); dx <= 1; dx++ {
			for dy := int64(-1); dy <= 1; dy++ {
				a.Push(a.String(fmt.Sprintf("%d:%d", x+dx, y+dy)))
			}
		}
		return a.End(reasonr.KindSet, 0, m), nil
	})
	reasonr.RegisterNative("Grid.steps", func(_ *reasonr.Arena, v []reasonr.Value) (reasonr.Value, error) {
		return reasonr.Int(abs(v[0].Int()-v[2].Int()) + abs(v[1].Int()-v[3].Int())), nil
	})
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func abs(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
