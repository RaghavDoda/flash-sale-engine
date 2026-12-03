function metricValue(data, name, key) {
  const metric = data && data.metrics && data.metrics[name];
  return metric && metric.values ? metric.values[key] : undefined;
}

export function textSummary(data) {
  const duration = data && data.state ? data.state.testRunDurationMs : 0;
  const lines = [`k6 summary (${Math.round((duration || 0) / 1000)}s)`];
  const durationMetric = data && data.metrics && data.metrics.http_req_duration;
  if (durationMetric && durationMetric.values) {
    const v = durationMetric.values;
    lines.push(`http_req_duration: p50=${v.med || 0} p95=${v['p(95)'] || 0} p99=${v['p(99)'] || 0}ms`);
  }
  const requests = metricValue(data, 'http_reqs', 'count');
  if (requests !== undefined) lines.push(`http_reqs: ${requests}`);
  const failed = metricValue(data, 'http_req_failed', 'rate');
  if (failed !== undefined) lines.push(`http_req_failed: ${(failed * 100).toFixed(2)}%`);
  return `${lines.join('\n')}\n`;
}
