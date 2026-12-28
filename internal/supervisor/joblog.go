package supervisor

import (
	"regexp"
	"strings"
	"time"
	"unicode"
)

// The lines actions/runner prints around a job, for example
//
//	2026-01-02 15:04:05Z: Listening for Jobs
//	2026-01-02 15:04:06Z: Running job: build
//	2026-01-02 15:08:10Z: Job build completed with result: Succeeded
//
// Their format isn't a stable API, so everything read from them is a hint:
// a line that doesn't match is ignored and nothing depends on a match.
var (
	runnerLineRE = regexp.MustCompile(`^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\dZ): (.+)$`)
	jobResultRE  = regexp.MustCompile(`^[A-Za-z]{1,40}$`)
)

// maxJobName bounds a job name, which comes from the workflow.
const maxJobName = 120

// JobLog follows one runner's output and picks out its job. The zero value
// is ready to use.
type JobLog struct {
	Listening bool      // the runner connected and is waiting, or has been
	Job       string    // the job's name, once it has started
	Started   time.Time // when the job started
	Result    string    // lower case, e.g. succeeded, failed or canceled
	Finished  time.Time // when the job finished

	rawJob string
}

// Observe reads one line of output and reports whether it announced the
// start of the job. A runner serves a single job, so only the first start
// counts: it is printed before any of the job's own code runs.
func (j *JobLog) Observe(line string) (started bool) {
	m := runnerLineRE.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
	if m == nil {
		return false
	}
	at, err := time.Parse("2006-01-02 15:04:05Z", m[1])
	if err != nil {
		return false
	}
	if m[2] == "Listening for Jobs" {
		j.Listening = true
		return false
	}
	if name, ok := strings.CutPrefix(m[2], "Running job: "); ok {
		if j.rawJob != "" {
			return false
		}
		j.rawJob, j.Job, j.Started = name, cleanJobName(name), at
		return true
	}
	if j.rawJob == "" {
		return false
	}
	result, ok := strings.CutPrefix(m[2], "Job "+j.rawJob+" completed with result: ")
	if ok && jobResultRE.MatchString(result) {
		j.Result, j.Finished = strings.ToLower(result), at
	}
	return false
}

// cleanJobName makes a job name safe to print: whoever writes the workflow
// chooses it, so control characters (terminal escapes) are replaced.
func cleanJobName(s string) string {
	r := []rune(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(s, "?")))
	if len(r) > maxJobName {
		r = append(r[:maxJobName-1], '…')
	}
	return string(r)
}
