# Starts kaliumstorage on http://localhost:8080 with admin / 1234567890 (the admin is only created when the database has no users).
Set-Location $PSScriptRoot
$env:KALIUMSTORAGE_BASE_URL = "http://localhost:8080"
$env:KALIUMSTORAGE_ADMIN_USER = "admin"
$env:KALIUMSTORAGE_ADMIN_PASSWORD = "1234567890"
$env:OTEL_EXPORTER_OTLP_ENDPOINT = "http://192.168.99.135:4318"
$env:OTEL_EXPORTER_OTLP_METRICS_ENDPOINT = "http://192.168.99.99:9090/api/v1/otlp/v1/metrics"
$env:OTEL_RESOURCE_ATTRIBUTES = "host.name=fondor"
$env:OTEL_SERVICE_NAME = "kaliumstorage"
$env:OTEL_TRACES_SAMPLER = "always_on"
go run ./cmd/kaliumstorage server start
