package main

import (
	"fmt"
	"regexp"
)

// allowedTarget is the private network range (10.0.0.0/8) the eval may send
// GOSEARCH_TOKEN to. Anything else needs --allow-any-target (local use).
var allowedTarget = regexp.MustCompile(`^http://10\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}:[0-9]{2,5}$`)

var allowedDepths = map[string]bool{"": true, "fast": true, "medium": true, "deep": true}

// checkTarget refuses a target outside the private bridge range unless
// allowAny is set: the eval attaches a bearer token to every request.
func checkTarget(target string, allowAny bool) error {
	if allowAny || allowedTarget.MatchString(target) {
		return nil
	}
	return fmt.Errorf("target %.80q is not in the allowed range http://10.x.x.x:PORT; pass --allow-any-target for local runs", target)
}

func checkDepth(depth string) error {
	if !allowedDepths[depth] {
		return fmt.Errorf("depth %.40q is not one of fast|medium|deep", depth)
	}
	return nil
}
