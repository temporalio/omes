import { ApplicationFailure, RawValue, type Headers } from '@temporalio/common';
import { temporal } from './protos/root';
import Payload = temporal.api.common.v1.Payload;
import IPayload = temporal.api.common.v1.IPayload;
import WorkflowState = temporal.omes.kitchen_sink.WorkflowState;
import IWorkflowState = temporal.omes.kitchen_sink.IWorkflowState;

// Actions sent through Go client updates can arrive as JSON. JSON.stringify
// turns Uint8Array into an object with numeric keys, which protobufjs does not
// accept as bytes when building a Payload for a child or workflow result.
export function payloadBytes(value: unknown): Uint8Array {
  if (value == null) return new Uint8Array();
  if (value instanceof Uint8Array) return value;
  if (Array.isArray(value)) return Uint8Array.from(value);
  if (typeof value === 'object') {
    const entries = Object.entries(value);
    if (entries.every(([key, byte]) => /^\d+$/.test(key) && Number.isInteger(byte))) {
      return Uint8Array.from(
        entries.sort(([a], [b]) => Number(a) - Number(b)).map(([, byte]) => byte as number),
      );
    }
  }
  throw ApplicationFailure.nonRetryable('Invalid protobuf payload bytes');
}

function normalizePayload(value: IPayload): Payload {
  const metadata: Record<string, Uint8Array> = {};
  for (const [key, bytes] of Object.entries(value.metadata ?? {})) {
    metadata[key] = payloadBytes(bytes);
  }
  return Payload.create({ metadata, data: payloadBytes(value.data) });
}

export function rawPayload(value: IPayload): RawValue {
  return RawValue.fromPayload(normalizePayload(value));
}

export function normalizeHeaders(headers: Record<string, IPayload> | null | undefined): Headers {
  return Object.fromEntries(
    Object.entries(headers ?? {}).map(([key, payload]) => [key, normalizePayload(payload)]),
  );
}

export function payloadsMatch(expected: IPayload, actual: IPayload): boolean {
  const messageType = 'temporal.omes.kitchen_sink.WorkflowState';
  const decoder = new TextDecoder();
  if (
    decoder.decode(payloadBytes(expected.metadata?.messageType)) === messageType &&
    decoder.decode(payloadBytes(actual.metadata?.messageType)) === messageType
  ) {
    const decodeState = (payload: IPayload): IWorkflowState => {
      const encoding = decoder.decode(payloadBytes(payload.metadata?.encoding));
      if (encoding === 'binary/protobuf') return WorkflowState.decode(payloadBytes(payload.data));
      if (encoding === 'json/protobuf') {
        return WorkflowState.fromObject(JSON.parse(decoder.decode(payloadBytes(payload.data))));
      }
      throw ApplicationFailure.nonRetryable(`Unsupported WorkflowState encoding ${encoding}`);
    };
    const expectedState = decodeState(expected).kvs ?? {};
    const actualState = decodeState(actual).kvs ?? {};
    const sortedEntries = (state: Record<string, string>) =>
      Object.entries(state).sort(([a], [b]) => a.localeCompare(b));
    return (
      JSON.stringify(sortedEntries(expectedState)) === JSON.stringify(sortedEntries(actualState))
    );
  }
  const expectedMetadata = expected.metadata ?? {};
  const actualMetadata = actual.metadata ?? {};
  const keys = Object.keys(expectedMetadata).sort();
  if (JSON.stringify(keys) !== JSON.stringify(Object.keys(actualMetadata).sort())) return false;
  for (const key of keys) {
    if (
      JSON.stringify(Array.from(payloadBytes(expectedMetadata[key]))) !==
      JSON.stringify(Array.from(payloadBytes(actualMetadata[key])))
    )
      return false;
  }
  return (
    JSON.stringify(Array.from(payloadBytes(expected.data))) ===
    JSON.stringify(Array.from(payloadBytes(actual.data)))
  );
}

export function describePayload(payload: IPayload): string {
  const encoding = new TextDecoder().decode(payloadBytes(payload.metadata?.encoding));
  const data = payloadBytes(payload.data);
  return encoding === 'json/plain'
    ? new TextDecoder().decode(data)
    : `${encoding} bytes [${Array.from(data).join(',')}]`;
}
