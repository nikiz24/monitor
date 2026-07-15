package monitor

import (
	"errors"
	"fmt"
	"sort"
	"unicode/utf8"
)

var (
	ErrInvalidMetricName   = errors.New("invalid prometheus metric name")
	ErrInvalidLabels       = errors.New("invalid prometheus labels")
	ErrLabelConflict       = errors.New("prometheus label conflict")
	ErrReservedMetricName  = errors.New("reserved monitor metric name")
	ErrNonMonotonicCounter = errors.New("non-monotonic counter operation")
)

// SnapshotLabel is the shared label representation used by validation and
// later snapshot encoders.
type SnapshotLabel struct {
	Name  string
	Value string
}

type validatedLabel = SnapshotLabel

func validateMetricName(name string) error {
	if !validPrometheusName(name, true) {
		return fmt.Errorf("%w: %q", ErrInvalidMetricName, name)
	}
	return nil
}

func validateCustomLabels(labels map[string]string) error {
	for name, value := range labels {
		if isReservedLabel(name) {
			return fmt.Errorf("%w: custom label %q is reserved", ErrLabelConflict, name)
		}
		if !validPrometheusName(name, false) {
			return fmt.Errorf("%w: invalid custom label name %q", ErrInvalidLabels, name)
		}
		if !utf8.ValidString(value) {
			return fmt.Errorf("%w: custom label %q has an invalid UTF-8 value", ErrInvalidLabels, name)
		}
	}
	return nil
}

func validateExporterCustomLabels(labels map[string]string) error {
	if err := validateCustomLabels(labels); err != nil {
		return err
	}
	for name := range labels {
		if isInternalMetricLabelName(name) {
			return fmt.Errorf("%w: custom label %q is reserved for monitor self-metrics", ErrLabelConflict, name)
		}
	}
	return nil
}

func validateLabelPairs(pairs []string, custom map[string]string) error {
	if len(pairs)%2 != 0 {
		return fmt.Errorf("%w: labels must be key/value pairs", ErrInvalidLabels)
	}

	for i := 0; i < len(pairs); i += 2 {
		name, value := pairs[i], pairs[i+1]
		if !validPrometheusName(name, false) {
			return fmt.Errorf("%w: invalid label name %q", ErrInvalidLabels, name)
		}
		if !utf8.ValidString(value) {
			return fmt.Errorf("%w: label %q has an invalid UTF-8 value", ErrInvalidLabels, name)
		}
		for previous := 0; previous < i; previous += 2 {
			if pairs[previous] == name {
				return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, name)
			}
		}
		if isReservedLabel(name) {
			return fmt.Errorf("%w: label %q is reserved", ErrLabelConflict, name)
		}
		if _, exists := custom[name]; exists {
			return fmt.Errorf("%w: label %q conflicts with custom label", ErrLabelConflict, name)
		}
	}
	return nil
}

func exportedCommonLabels(config Config) ([]SnapshotLabel, error) {
	if err := validateCustomLabels(config.CustomLabels); err != nil {
		return nil, err
	}
	if !utf8.ValidString(config.InstanceIP) {
		return nil, fmt.Errorf("%w: _instance_ has an invalid UTF-8 value", ErrInvalidLabels)
	}
	if !utf8.ValidString(config.ServiceName) {
		return nil, fmt.Errorf("%w: _target_ has an invalid UTF-8 value", ErrInvalidLabels)
	}

	labels := make([]SnapshotLabel, 0, 3+len(config.CustomLabels))
	labels = append(labels,
		SnapshotLabel{Name: "_instance_", Value: config.InstanceIP},
		SnapshotLabel{Name: "instance", Value: config.InstanceIP},
		SnapshotLabel{Name: "_target_", Value: config.ServiceName},
	)
	for name, value := range config.CustomLabels {
		labels = append(labels, SnapshotLabel{Name: name, Value: value})
	}
	sort.Slice(labels, func(i, j int) bool {
		return labels[i].Name < labels[j].Name
	})
	return labels, nil
}

func validPrometheusName(name string, metric bool) bool {
	if len(name) == 0 || !validPrometheusInitial(name[0], metric) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !validPrometheusSubsequent(name[i], metric) {
			return false
		}
	}
	return true
}

func validPrometheusInitial(ch byte, metric bool) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch == '_' || metric && ch == ':'
}

func validPrometheusSubsequent(ch byte, metric bool) bool {
	return validPrometheusInitial(ch, metric) || ch >= '0' && ch <= '9'
}

func isReservedLabel(name string) bool {
	switch name {
	case "__name__", "_instance_", "instance", "_target_", "le", "quantile":
		return true
	default:
		return false
	}
}
