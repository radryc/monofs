package logengine

import "strings"

// collectChunkTenant returns the single tenant represented by a chunk. A chunk
// that mixes tenants is treated as tenantless so discovery will skip it rather
// than leak one tenant's services into another tenant's catalog.
func collectChunkTenant(logs []LogRecord, metrics []MetricRecord, spans []SpanRecord) string {
	tenant := ""
	mixed := false
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" || mixed {
			return
		}
		if tenant == "" {
			tenant = value
			return
		}
		if value != tenant {
			mixed = true
			tenant = ""
		}
	}
	for _, record := range logs {
		add(record.Tenant)
	}
	for _, record := range metrics {
		add(record.Tenant)
	}
	for _, record := range spans {
		add(record.Tenant)
	}
	return tenant
}

func collectLogAssetTypes(logs []LogRecord) map[string]string {
	out := make(map[string]string)
	for _, record := range logs {
		addAssetType(out, record.Service, record.Labels)
	}
	return out
}

func collectMetricAssetTypes(metrics []MetricRecord) map[string]string {
	out := make(map[string]string)
	for _, record := range metrics {
		addAssetType(out, record.Service, record.Labels)
	}
	return out
}

func collectSpanAssetTypes(spans []SpanRecord) map[string]string {
	out := make(map[string]string)
	for _, record := range spans {
		addAssetType(out, record.Service, record.Attributes)
	}
	return out
}

func addAssetType(out map[string]string, service string, attrs map[string]string) {
	if service == "" {
		return
	}
	assetType := firstNonEmptyString(
		attrs["guardian.asset.type"],
		attrs["guardian_asset_type"],
	)
	if assetType == "" {
		return
	}
	if current := out[service]; current == "" || assetType != current {
		out[service] = assetType
	}
}

func collectLogServiceStats(logs []LogRecord) map[string]ServiceManifestStats {
	out := make(map[string]ServiceManifestStats)
	for _, record := range logs {
		if record.Service == "" {
			continue
		}
		stats := out[record.Service]
		stats.LogCount++
		if isErrorLevel(record.Level) {
			stats.ErrorCount++
		}
		out[record.Service] = stats
	}
	return out
}

func collectMetricServiceStats(metrics []MetricRecord) map[string]ServiceManifestStats {
	seen := make(map[string]map[string]struct{})
	for _, record := range metrics {
		if record.Service == "" || record.MetricName == "" {
			continue
		}
		set := seen[record.Service]
		if set == nil {
			set = make(map[string]struct{})
			seen[record.Service] = set
		}
		set[metricSeriesKey(record)] = struct{}{}
	}
	out := make(map[string]ServiceManifestStats, len(seen))
	for service, set := range seen {
		out[service] = ServiceManifestStats{MetricSeries: len(set)}
	}
	return out
}

func collectSpanServiceStats(spans []SpanRecord) map[string]ServiceManifestStats {
	out := make(map[string]ServiceManifestStats)
	for _, record := range spans {
		if record.Service == "" {
			continue
		}
		stats := out[record.Service]
		stats.TraceCount++
		if strings.Contains(strings.ToUpper(strings.TrimSpace(record.StatusCode)), "ERROR") {
			stats.TraceErrorCount++
		}
		out[record.Service] = stats
	}
	return out
}

func isErrorLevel(level string) bool {
	level = strings.ToUpper(strings.TrimSpace(level))
	return level == "ERROR" || level == "FATAL"
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
