package lines

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func collect(pieces []string, whole ...string) []string {
	got := []string{}
	w := NewWriter(func(line string) { got = append(got, line) }, whole...)
	for _, p := range pieces {
		_, _ = w.Write([]byte(p))
	}
	_ = w.Close()
	return got
}

func TestLines(t *testing.T) {
	assert.Equal(t, []string{"one", "", "two", "end"}, collect([]string{"on", "e\r\n\ntw", "o\nend"}))
	assert.Empty(t, collect([]string{""}))
	assert.Equal(t, []string{"x"}, collect([]string{"x\n"}))
}

func TestLineWithoutEnd(t *testing.T) {
	const size = 10 << 20
	var pieces []string
	for range size / 1000 {
		pieces = append(pieces, strings.Repeat("ä", 500))
	}
	total := 0
	for _, line := range collect(pieces) {
		if len(line) > Max {
			t.Fatalf("a line has %d bytes", len(line))
		}
		assert.Equal(t, 0, len(line)%2, "a character was cut")
		total += len(line)
	}
	assert.Equal(t, size/1000*1000, total)

	exact := strings.Repeat("x", Max)
	assert.Equal(t, []string{exact, "next"}, collect([]string{exact + "\nnext\n"}))
	assert.Equal(t, []string{exact, "y", "next"}, collect([]string{exact + "y\nnext\n"}))
}

func TestValuesStayWhole(t *testing.T) {
	const secret = "s3cret-value"
	for before := Max - len(secret) - 2; before < Max+2; before++ {
		text := strings.Repeat("x", before) + secret + strings.Repeat("y", 100)
		for _, pieces := range [][]string{{text}, {text + "\n"}, {text[:Max], text[Max:]}} {
			got := collect(pieces, "other", secret)
			assert.Equal(t, text, strings.Join(got, ""))
			found := false
			for _, line := range got {
				found = found || strings.Contains(line, secret)
			}
			assert.True(t, found, "cut at %d", before)
		}
	}
	repeated := strings.Repeat("a", 3*Max)
	assert.Equal(t, repeated, strings.Join(collect([]string{repeated}, "aaaaaa"), ""))
}
