import { operation, service } from 'nexus-rpc';
import { rawValueTypeInfo } from '@temporalio/common/lib/converter/payload-converter';
import type { RawValue } from '@temporalio/common';
import type { temporal } from './protos/root';

export const kitchenSinkNexusService = service('kitchen-sink', {
  execute: operation<temporal.omes.kitchen_sink.INexusOperationRequest, RawValue>({
    outputType: rawValueTypeInfo,
  }),
});
