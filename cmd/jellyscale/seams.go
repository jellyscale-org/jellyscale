package main

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

// seam is a timing a check may change through JELLYSCALE_TEST_<name>. Unset, it
// is production's.
func seam(name string, production time.Duration) time.Duration {
	value, set := os.LookupEnv("JELLYSCALE_TEST_" + name)
	if !set {
		return production
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		refuse(fmt.Sprintf("Not started: JELLYSCALE_TEST_%s is not a duration.", name))
	}
	return parsed
}

// countSeam is a count a check may lower through JELLYSCALE_TEST_<name>, never
// raise. Unset, it is production's.
func countSeam(name string, production int) int {
	value, set := os.LookupEnv("JELLYSCALE_TEST_" + name)
	if !set {
		return production
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 || parsed > production {
		refuse(fmt.Sprintf("Not started: JELLYSCALE_TEST_%s is not a count from 1 to %d.", name, production))
	}
	return parsed
}
