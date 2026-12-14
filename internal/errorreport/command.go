package errorreport

import (
	"context"
	"fmt"
	"io"
)

// Command implements `<binary> error-reporting status|test` against the
// service's environment (the same env file the service loads).
func Command(ctx context.Context, args []string, lookup func(string) (string, bool), prefix, service string, stdout, stderr io.Writer) int {
	usage := fmt.Sprintf("usage: %s error-reporting status | test", service)
	if len(args) != 1 || (args[0] != "status" && args[0] != "test") {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	policy, err := LoadPolicy(lookup, prefix)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", service, err)
		return 2
	}
	if args[0] == "status" {
		fmt.Fprintf(stdout, "error reporting: %s\n", policy.Describe())
		return 0
	}
	if !policy.Enabled {
		fmt.Fprintf(stderr, "%s: error reporting is %s.\n", service, policy.Describe())
		if !policy.DoNotTrack {
			fmt.Fprintf(stderr, "Set %s%s=on and %s%s to your OTLP/HTTP collector to enable it.\n", prefix, SwitchVariable, prefix, EndpointVariable)
		}
		return 1
	}
	if err := New(policy, service, "").SendTest(ctx); err != nil {
		fmt.Fprintf(stderr, "%s: test report to %s failed: %v\n", service, policy.Target(), err)
		return 1
	}
	fmt.Fprintf(stdout, "test report delivered to %s\n", policy.Target())
	return 0
}
