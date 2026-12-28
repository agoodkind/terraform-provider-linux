package textedit

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// cronMarker precedes each job managed by the provider, the way Ansible
// tags its jobs with "#Ansible: <name>".
const (
	cronMarker         = "# Terraform: "
	cronScheduleFields = 5
)

var errInvalidSchedule = errors.New("invalid schedule")

// CronJob is a crontab entry.
type CronJob struct {
	// Name identifies the job in the crontab.
	Name string
	// Schedule holds the five time fields, or a nickname such as @daily.
	Schedule string
	Command  string
	// Disabled jobs are kept commented out.
	Disabled bool
}

// ParseSchedule validates a cron schedule and normalizes its spacing.
//
// A valid schedule has either a single @nickname or five space-separated
// time fields without leading @ or # characters.
//
// Example input and output:
//
//	"0   2 * * *" -> "0 2 * * *"
func ParseSchedule(schedule string) (string, error) {
	fields := strings.Fields(schedule)
	switch {
	case len(fields) == 1 && strings.HasPrefix(fields[0], "@"):
	case len(fields) == cronScheduleFields:
		for _, field := range fields {
			if strings.HasPrefix(field, "@") || strings.HasPrefix(field, "#") {
				slog.Warn("invalid cron schedule field", "schedule", schedule, "field", field)

				return "", fmt.Errorf("%w %q", errInvalidSchedule, schedule)
			}
		}
	default:
		slog.Warn("invalid cron schedule format", "schedule", schedule)

		return "", fmt.Errorf(
			"%w %q: expected five fields, such as \"*/5 * * * *\", or a nickname such as \"@daily\"",
			errInvalidSchedule,
			schedule,
		)
	}

	return strings.Join(fields, " "), nil
}

// findCronJob returns the indexes of the marker and job lines of name, or -1.
func findCronJob(doc *lines, name string) (int, int) {
	marker := doc.index(cronMarker + name)
	if marker < 0 || marker+1 >= len(doc.items) {
		return -1, -1
	}

	return marker, marker + 1
}

// FindCronJob returns the crontab entry tagged with name and whether it
// exists.
//
// Each managed entry has a "# Terraform: <name>" marker line followed by
// the schedule and command line, optionally commented out when disabled.
//
// Example crontab:
//
//	# Terraform: backup
//	0 2 * * * /usr/local/bin/backup.sh
//
// Result for "backup":
//
//	CronJob{Name: "backup", Schedule: "0 2 * * *", Command: "/usr/local/bin/backup.sh"}, true
func FindCronJob(crontab, name string) (CronJob, bool) {
	doc := split(crontab)
	_, idx := findCronJob(doc, name)
	if idx < 0 {
		return CronJob{}, false
	}

	job := CronJob{Name: name}
	line := doc.items[idx]
	if strings.HasPrefix(line, "#") {
		job.Disabled = true
		line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
	}

	fieldCount := cronScheduleFields
	if strings.HasPrefix(line, "@") {
		fieldCount = 1
	}

	fields := strings.Fields(line)
	if len(fields) <= fieldCount {
		return CronJob{}, false
	}

	job.Schedule = strings.Join(fields[:fieldCount], " ")
	// The command keeps its own spacing: drop the schedule fields only.
	rest := line

	for range fieldCount {
		rest = strings.TrimLeft(rest, " \t")
		rest = rest[strings.IndexAny(rest, " \t"):]
	}

	job.Command = strings.TrimLeft(rest, " \t")

	return job, true
}

func (j CronJob) line() string {
	line := j.Schedule + " " + j.Command
	if j.Disabled {
		line = "#" + line
	}

	return line
}

// SetCronJob returns crontab with job added or updated in place.
//
// When a job with job.Name already exists, its command line is replaced.
// Otherwise the marker and command line are appended.
//
// Example output lines:
//
//	# Terraform: backup
//	0 2 * * * /usr/local/bin/backup.sh
func SetCronJob(crontab string, job CronJob) string {
	doc := split(crontab)
	if _, idx := findCronJob(doc, job.Name); idx >= 0 {
		doc.items[idx] = job.line()

		return doc.String()
	}

	doc.insert(len(doc.items), cronMarker+job.Name, job.line())

	return doc.String()
}

// RemoveCronJob returns crontab without the marker and line for name.
//
// When no entry with name exists, crontab is returned unchanged.
//
// Example input and output for removing "backup":
//
//	"# Terraform: backup\n0 2 * * * /bin/true\n" -> ""
func RemoveCronJob(crontab, name string) string {
	doc := split(crontab)
	marker, idx := findCronJob(doc, name)
	if marker < 0 {
		return crontab
	}

	doc.items = append(doc.items[:marker], doc.items[idx+1:]...)

	return doc.String()
}
