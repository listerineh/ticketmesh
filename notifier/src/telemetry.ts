// Loaded with `node --import ./dist/telemetry.js dist/server.js`, before any
// other module: instrumentations patch http, fastify, mongodb and pino when
// those are first loaded, so the SDK must start first.
//
// Configuration comes from the standard OTEL_* env vars (service name,
// endpoint, protocol, resource attributes). Without an endpoint nothing
// starts, so tests and local runs need no collector.
import { FastifyOtelInstrumentation } from '@fastify/otel';
import { OTLPMetricExporter } from '@opentelemetry/exporter-metrics-otlp-proto';
import { OTLPTraceExporter } from '@opentelemetry/exporter-trace-otlp-proto';
import { HttpInstrumentation } from '@opentelemetry/instrumentation-http';
import { MongoDBInstrumentation } from '@opentelemetry/instrumentation-mongodb';
import { PinoInstrumentation } from '@opentelemetry/instrumentation-pino';
import { PeriodicExportingMetricReader } from '@opentelemetry/sdk-metrics';
import { NodeSDK } from '@opentelemetry/sdk-node';

const probes = new Set(['/healthz', '/readyz']);

let sdk: NodeSDK | undefined;

if (process.env.OTEL_EXPORTER_OTLP_ENDPOINT) {
  sdk = new NodeSDK({
    traceExporter: new OTLPTraceExporter(),
    metricReaders: [
      new PeriodicExportingMetricReader({
        exporter: new OTLPMetricExporter(),
        exportIntervalMillis: Number(process.env.OTEL_METRIC_EXPORT_INTERVAL ?? 60_000),
      }),
    ],
    instrumentations: [
      // Health probes run every few seconds; tracing them is pure noise.
      new HttpInstrumentation({ ignoreIncomingRequestHook: (req) => probes.has((req.url ?? '').split('?')[0] ?? '') }),
      new FastifyOtelInstrumentation({ registerOnInitialization: true, ignorePaths: (opts) => probes.has(opts.url) }),
      // Statement text can carry user data; keep only the operation shape.
      new MongoDBInstrumentation({ enhancedDatabaseReporting: false }),
      // Adds trace_id / span_id to every log line written inside a span.
      new PinoInstrumentation(),
    ],
  });
  sdk.start();
}

/** Flushes pending spans and metrics; call last during shutdown. */
export async function shutdownTelemetry(): Promise<void> {
  await sdk?.shutdown();
}
