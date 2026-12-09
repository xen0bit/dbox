package agent

import "regexp"

// A request that asks for information is not a request to change the
// project. The prompt says so, but a small model will still fix a failing
// test it was only asked to report. Code enforces the scope: no edit or
// write on a read-only request, and no test-suite offer unless the request
// asks to run one (or a file just changed).
func readOnlyRequest(req string) bool {
	if changeRe.MatchString(req) {
		return false
	}
	return questionRe.MatchString(req) || runOnlyRe.MatchString(req)
}

// asksToRun: the request asks for a command whose output is the point.
func asksToRun(req string) bool {
	return runOnlyRe.MatchString(req)
}

var (
	// changeRe are the verbs of a request that asks for work on the files.
	changeRe = regexp.MustCompile(`(?i)\b(fix|change|set|update|add|remove|delete|create|write|make|rename|move|install|start|stop|apply|commit|push|revert|bump|increase|decrease|raise|lower|replace|edit|modify|implement|refactor|restore|reset|enable|disable|configure|repair|resolve|enhance|improve|extend|expand|rewrite|redesign|optimize|complete|address)\b`)

	// questionRe are the forms of a request for an answer, not an action.
	questionRe = regexp.MustCompile(`(?i)(\b(what|which|when|where|who|why|how)\b|tell me|report|explain|describe|show me|list|review|inspect|audit)`)

	// runOnlyRe are requests to run or verify something: read-only for the
	// files, but a test, build or check is exactly what is wanted.
	runOnlyRe = regexp.MustCompile(`(?i)\b(run|rerun|build|lint|verify|check|test|compile)\b`)
)
