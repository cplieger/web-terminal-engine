package terminal

import (
	"slices"
	"sort"
)

// maxSupersedePoints caps a supersede frame's translation at 32 KiB of points.
const maxSupersedePoints = 2048

// supersedePoint pairs a line index in the superseded space with the index of
// the row that now holds that line's first cell.
type supersedePoint struct{ oldIdx, newIdx uint64 }

// supersedeMap is one supersede frame's payload: every line below below is
// superseded, and points translate an old index to its new row. points are in
// ascending order of both fields.
type supersedeMap struct {
	points []supersedePoint
	below  uint64
}

// translateSuperseded maps old index x to the new row holding its first cell,
// the rule web/src/supersede.ts mirrors (wire-golden/supersede-translate.json):
// linear between two points, slope 1 past the last, and below the first point
// slope 1 down to below. With no points every index maps to below.
func translateSuperseded(below uint64, points []supersedePoint, x uint64) uint64 {
	if len(points) == 0 {
		return below
	}
	i := sort.Search(len(points), func(i int) bool { return points[i].oldIdx > x })
	if i == 0 {
		first := points[0]
		if first.oldIdx-x >= first.newIdx || first.newIdx-(first.oldIdx-x) < below {
			return below
		}
		return first.newIdx - (first.oldIdx - x)
	}
	p := points[i-1]
	if i < len(points) {
		q := points[i]
		return p.newIdx + (x-p.oldIdx)*(q.newIdx-p.newIdx)/(q.oldIdx-p.oldIdx)
	}
	return p.newIdx + (x - p.oldIdx)
}

// untranslateSuperseded is translateSuperseded's inverse on the same points:
// the old index whose translation starts at y, exact wherever the map has
// slope 1.
func untranslateSuperseded(points []supersedePoint, y uint64) uint64 {
	i := sort.Search(len(points), func(i int) bool { return points[i].newIdx > y })
	if i == 0 {
		first := points[0]
		if first.newIdx-y > first.oldIdx {
			return 0
		}
		return first.oldIdx - (first.newIdx - y)
	}
	p := points[i-1]
	if i < len(points) {
		q := points[i]
		return p.oldIdx + (y-p.newIdx)*(q.oldIdx-p.oldIdx)/(q.newIdx-p.newIdx)
	}
	return p.oldIdx + (y - p.newIdx)
}

// composeTranslation returns the map that applies a, then b, for a relayout b
// made before a was sent. Its breakpoints are a's and b's pulled back through
// a, each mapped through both, so it agrees with the two applied in turn at
// every line start either moved.
func composeTranslation(a, b supersedeMap) supersedeMap {
	if len(a.points) == 0 || len(b.points) == 0 {
		return supersedeMap{below: b.below}
	}
	olds := make([]uint64, 0, len(a.points)+len(b.points))
	for _, p := range a.points {
		olds = append(olds, p.oldIdx)
	}
	for _, p := range b.points {
		olds = append(olds, untranslateSuperseded(a.points, p.oldIdx))
	}
	slices.Sort(olds)
	olds = slices.Compact(olds)
	points := make([]supersedePoint, len(olds))
	for i, x := range olds {
		points[i] = supersedePoint{x, translateSuperseded(b.below, b.points, translateSuperseded(a.below, a.points, x))}
	}
	return supersedeMap{below: b.below, points: capSupersedePoints(points)}
}

// capSupersedePoints keeps the oldest point and the newest
// maxSupersedePoints-1: a reader is likelier near the bottom of history.
func capSupersedePoints(points []supersedePoint) []supersedePoint {
	if len(points) <= maxSupersedePoints {
		return points
	}
	return append([]supersedePoint{points[0]}, points[len(points)-maxSupersedePoints+1:]...)
}
