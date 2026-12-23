package store

import (
	"bytes"
	"encoding/json"
	"time"
)

type repoJSON struct {
	FullName               string
	Owner                  string
	Name                   string
	InstallationID         int64
	DefaultBranch          string
	DefaultBranchSHA       string
	UpdatedAt              json.RawMessage
	MigrationState         string
	MigrationPRNumber      int
	MigrationPRURL         string
	MigrationBranch        string
	MigrationLegacySHA     string
	MigrationNextAttemptAt json.RawMessage
	MigrationCreatedAt     json.RawMessage
	MigrationLastCheckedAt json.RawMessage
	MigrationError         string
}

// UnmarshalJSON accepts both current RFC3339 timestamps and legacy Unix-second
// values stored in queued job payloads by older versions.
func (r *Repo) UnmarshalJSON(data []byte) error {
	var raw repoJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	updatedAt, err := unmarshalRepoTime(raw.UpdatedAt)
	if err != nil {
		return err
	}
	nextAttemptAt, err := unmarshalRepoTime(raw.MigrationNextAttemptAt)
	if err != nil {
		return err
	}
	createdAt, err := unmarshalRepoTime(raw.MigrationCreatedAt)
	if err != nil {
		return err
	}
	lastCheckedAt, err := unmarshalRepoTime(raw.MigrationLastCheckedAt)
	if err != nil {
		return err
	}
	*r = Repo{
		FullName:               raw.FullName,
		Owner:                  raw.Owner,
		Name:                   raw.Name,
		InstallationID:         raw.InstallationID,
		DefaultBranch:          raw.DefaultBranch,
		DefaultBranchSHA:       raw.DefaultBranchSHA,
		UpdatedAt:              updatedAt,
		MigrationState:         raw.MigrationState,
		MigrationPRNumber:      raw.MigrationPRNumber,
		MigrationPRURL:         raw.MigrationPRURL,
		MigrationBranch:        raw.MigrationBranch,
		MigrationLegacySHA:     raw.MigrationLegacySHA,
		MigrationNextAttemptAt: nextAttemptAt,
		MigrationCreatedAt:     createdAt,
		MigrationLastCheckedAt: lastCheckedAt,
		MigrationError:         raw.MigrationError,
	}
	return nil
}

func unmarshalRepoTime(raw json.RawMessage) (time.Time, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return time.Time{}, nil
	}
	if trimmed[0] == '"' {
		var t time.Time
		if err := json.Unmarshal(trimmed, &t); err != nil {
			return time.Time{}, err
		}
		return t, nil
	}
	var unix int64
	if err := json.Unmarshal(trimmed, &unix); err != nil {
		return time.Time{}, err
	}
	if unix == 0 {
		return time.Time{}, nil
	}
	return time.Unix(unix, 0), nil
}
