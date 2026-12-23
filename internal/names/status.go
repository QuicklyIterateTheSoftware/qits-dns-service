package names

import (
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// ProjectStatus is one project's sources, as the API shows them.
type ProjectStatus struct {
	Project string
	// Known is false while no event said which sources the project has.
	Known   bool
	Sources []SourceStatus
	// Ignored are what events said of the platform's own project and was not
	// followed.
	Ignored []projection.Ignored
}

// SourceStatus is one source, how its last read went and what it may not
// give.
type SourceStatus struct {
	Application string
	Path        string
	// Listed is false for a source that the wrapper no longer lists, whose
	// names stay until every one it lists has given a list.
	Listed bool
	// Names is how many names its last valid list has; null before the first.
	Names *int
	// ReadAt is when that list was read, TriedAt when the source was last asked.
	ReadAt  *time.Time
	TriedAt *time.Time
	// Error is why the last attempt gave no valid list; null when it did.
	Error *string
}

// Status is what is known of every project's sources.
func Status(projects []projection.ProjectNames) []ProjectStatus {
	out := []ProjectStatus{}
	for _, p := range projects {
		ps := ProjectStatus{Project: p.Project, Known: p.Known, Sources: []SourceStatus{}, Ignored: append([]projection.Ignored{}, p.Ignored...)}
		for _, s := range p.Sources {
			st := SourceStatus{Application: s.Application, Path: s.Path, Listed: !s.Held, ReadAt: instant(s.ReadAt), TriedAt: instant(s.TriedAt)}
			if s.Names != nil {
				n := len(s.Names)
				st.Names = &n
			}
			if s.Error != "" {
				st.Error = &s.Error
			}
			ps.Sources = append(ps.Sources, st)
		}
		out = append(out, ps)
	}
	return out
}

func instant(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Findings is f without its nil lists, for JSON.
func Findings(f []records.Finding) []records.Finding {
	if f == nil {
		return []records.Finding{}
	}
	return f
}
