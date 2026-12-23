# Starts ncclone on http://localhost:8080. For a database without users, set NCCLONE_ADMIN_USER and NCCLONE_ADMIN_PASSWORD
# in the terminal first: they create the admin. The server listens on every network interface, so choose a strong password.
Set-Location $PSScriptRoot
$env:NCCLONE_BASE_URL = "http://localhost:8080"
$env:OTEL_EXPORTER_OTLP_ENDPOINT = "http://192.168.99.135:4318"
$env:OTEL_EXPORTER_OTLP_METRICS_ENDPOINT = "http://192.168.99.99:9090/api/v1/otlp/v1/metrics"
$env:OTEL_RESOURCE_ATTRIBUTES = "host.name=fondor"
$env:OTEL_SERVICE_NAME = "ncclone"
$env:OTEL_TRACES_SAMPLER = "always_on"
go run ./cmd/ncclone server start
