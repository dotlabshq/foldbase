package readmodel

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
)

// A payload's numbers arrive as json.Number: the text the client wrote
// (ADR-018). These helpers turn that text into what a column can hold without
// passing through a float64 unless the column is one.

var integerLiteral = regexp.MustCompile(`^-?[0-9]+$`)

// numberOf gives a number the same shape whichever way it came: a payload's
// json.Number as it is, a definition's literal (decoded as float64) as its
// shortest text.
func numberOf(v any) (json.Number, bool) {
	switch n := v.(type) {
	case json.Number:
		return n, true
	case float64:
		return json.Number(strconv.FormatFloat(n, 'f', -1, 64)), true
	case int:
		return json.Number(strconv.Itoa(n)), true
	case int64:
		return json.Number(strconv.FormatInt(n, 10)), true
	}
	return "", false
}

// wholeInt reads n as an int64 when it denotes a whole number that fits:
// `42`, and also `1e3` or `2.0`. exact=false means it is not such a number;
// tooBig means it is a whole number no int64 holds.
func wholeInt(n json.Number) (i int64, exact, tooBig bool) {
	s := string(n)
	if integerLiteral.MatchString(s) {
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, false, true
		}
		return i, true, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(f, 0) {
		return 0, false, true
	}
	if f != math.Trunc(f) {
		return 0, false, false
	}
	// A fraction or exponent spelling goes through a float64; past 2^53 that
	// is no longer certainly the number written.
	if math.Abs(f) >= 1<<53 {
		return 0, false, true
	}
	return int64(f), true, false
}

// bindNumber turns a number into the value bound to a column of colType.
func bindNumber(n json.Number, column, colType string) (any, error) {
	switch ColType(colType) {
	case ColText:
		return string(n), nil
	case ColReal:
		f, err := strconv.ParseFloat(string(n), 64)
		if err != nil || math.IsInf(f, 0) {
			return nil, &FoldError{fmt.Sprintf("set %q: %s is not a number a real column can hold", column, n)}
		}
		return f, nil
	default: // integer, boolean
		i, exact, tooBig := wholeInt(n)
		if exact {
			return i, nil
		}
		if tooBig {
			return nil, &FoldError{fmt.Sprintf(
				"set %q: %s is a whole number an integer column cannot hold exactly — send it as a string into a text column", column, n)}
		}
		// A fraction into an integer column binds as it always has.
		f, _ := strconv.ParseFloat(string(n), 64)
		return f, nil
	}
}

// queryNumber is a filter or paging value: an exact integer when it is one.
func queryNumber(n json.Number) any {
	if i, exact, _ := wholeInt(n); exact {
		return i
	}
	if f, err := strconv.ParseFloat(string(n), 64); err == nil {
		return f
	}
	return string(n)
}
