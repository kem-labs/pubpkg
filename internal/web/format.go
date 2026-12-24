package web

import (
	"errors"
	"fmt"
	"html/template"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// templateFuncs are the functions the templates may call.
var templateFuncs = template.FuncMap{
	"date":     func(t time.Time) string { return t.UTC().Format("2006-01-02") },
	"datetime": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") },
	"longdate": func(t time.Time) string { return t.UTC().Format("Jan 2, 2006") },
	"ago":      func(t time.Time) string { return ago(time.Now(), t) },
	"count":    compact,
	"bytes":    byteSize,
	"plural":   plural,
	"dict":     dict,
}

// ago says how long before now t was, the way pub.dev does: "3 hours ago",
// "12 days ago", "13 months ago".
func ago(now, t time.Time) string {
	d := now.Sub(t)
	unit := func(n int, name string) string {
		if n == 1 {
			return "1 " + name + " ago"
		}
		return strconv.Itoa(n) + " " + name + "s ago"
	}
	const day = 24 * time.Hour
	switch {
	case d < time.Minute:
		return "in the last minute"
	case d < time.Hour:
		return unit(int(d/time.Minute), "minute")
	case d < day:
		return unit(int(d/time.Hour), "hour")
	case d < 60*day:
		return unit(int(d/day), "day")
	case d < 2*365*day:
		return unit(int(d/(30*day)), "month")
	}
	return unit(int(d/(365*day)), "year")
}

// number turns the integers the templates hold into an int64.
func number(v any) int64 {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int64(rv.Uint())
	}
	return 0
}

// compact writes a count in at most three digits: 942, 8.48k, 19.1M.
func compact(v any) string {
	n := number(v)
	short := func(x float64, suffix string) string {
		// Three significant digits, cut rather than rounded up into the
		// next unit.
		digits := 2
		if x >= 100 {
			digits = 0
		} else if x >= 10 {
			digits = 1
		}
		scale := math.Pow(10, float64(digits))
		return strconv.FormatFloat(math.Floor(x*scale)/scale, 'f', digits, 64) + suffix
	}
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1_000_000:
		return short(float64(n)/1e3, "k")
	case n < 1_000_000_000:
		return short(float64(n)/1e6, "M")
	}
	return short(float64(n)/1e9, "B")
}

func plural(v any, one, many string) string {
	if number(v) == 1 {
		return one
	}
	return many
}

// dict makes a map from pairs of a name and a value, to give a template
// more than one thing.
func dict(pairs ...any) (map[string]any, error) {
	if len(pairs)%2 != 0 {
		return nil, errors.New("dict needs names and values in pairs")
	}
	m := make(map[string]any, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		name, ok := pairs[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict: name %v is not a string", pairs[i])
		}
		m[name] = pairs[i+1]
	}
	return m, nil
}

// size writes a number of bytes for a person.
func size(n int64) string {
	switch {
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
	case n >= 1<<10:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 1, 64) + " KB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

// sparkline draws counts as a small chart, the newest on the right.
func sparkline(counts []int64) template.HTML {
	const width, height, pad = 190.0, 60.0, 3.0
	var top int64 = 1
	for _, c := range counts {
		top = max(top, c)
	}
	var line strings.Builder
	for i, c := range counts {
		x := pad
		if len(counts) > 1 {
			x += float64(i) * (width - 2*pad) / float64(len(counts)-1)
		}
		y := height - pad - float64(c)/float64(top)*(height-2*pad)
		fmt.Fprintf(&line, "%.1f,%.1f ", x, y)
	}
	points := strings.TrimSpace(line.String())
	area := fmt.Sprintf("%.1f,%.1f %s %.1f,%.1f", pad, height-pad, points, width-pad, height-pad)
	// Only numbers go into the markup.
	return template.HTML(fmt.Sprintf(
		`<svg class="sparkline" viewBox="0 0 %.0f %.0f" role="img" aria-label="Downloads per week over the past %d weeks">`+
			`<polygon class="sparkline-area" points="%s"/><polyline class="sparkline-line" points="%s"/></svg>`,
		width, height, len(counts), area, points))
}

// byteSize writes a size the way people read it: "812 B", "1.4 MB".
func byteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	value, names := float64(n)/unit, []string{"KB", "MB", "GB", "TB"}
	i := 0
	for value >= unit && i < len(names)-1 {
		value /= unit
		i++
	}
	if value >= 100 {
		return strconv.FormatFloat(value, 'f', 0, 64) + " " + names[i]
	}
	return strconv.FormatFloat(value, 'f', 1, 64) + " " + names[i]
}
