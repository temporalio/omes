package io.temporal.omes.workerlib.kitchensink;

import io.nexusrpc.Operation;
import io.nexusrpc.Service;
import io.temporal.common.converter.RawValue;
import io.temporal.omes.KitchenSink;

@Service(name = "kitchen-sink")
public interface KitchenSinkNexusService {
  @Operation(name = "execute")
  RawValue execute(KitchenSink.NexusOperationRequest request);
}
