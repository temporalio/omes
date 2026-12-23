package io.temporal.omes.workerlib.kitchensink;

import static io.temporal.omes.workerlib.kitchensink.KitchenSinkWorkflowImpl.toJavaDuration;

import io.temporal.client.StartActivityOptions;
import io.temporal.common.converter.RawValue;
import io.temporal.failure.ApplicationFailure;
import io.temporal.omes.KitchenSink;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;

// Maps an ExecuteActivityAction to its registered activity name and args.
// Shared by the workflow-scheduled path and the standalone-activity path.
public final class ActivityDispatch {
  final String type;
  final List<Object> args;

  private ActivityDispatch(String type, List<Object> args) {
    this.type = type;
    this.args = args;
  }

  static StartActivityOptions.Builder standaloneOptions(
      KitchenSink.ExecuteActivityAction activity, String id, String fallbackTaskQueue) {
    StartActivityOptions.Builder options =
        StartActivityOptions.newBuilder()
            .setId(id)
            .setTaskQueue(
                activity.getTaskQueue().isEmpty() ? fallbackTaskQueue : activity.getTaskQueue())
            .setPriority(KitchenSinkWorkflowImpl.activityPriority(activity));
    if (activity.hasStartToCloseTimeout()) {
      options.setStartToCloseTimeout(toJavaDuration(activity.getStartToCloseTimeout()));
    } else if (!activity.hasScheduleToCloseTimeout()) {
      options.setStartToCloseTimeout(Duration.ofSeconds(30));
    }
    if (activity.hasScheduleToCloseTimeout()) {
      options.setScheduleToCloseTimeout(toJavaDuration(activity.getScheduleToCloseTimeout()));
    }
    if (activity.hasScheduleToStartTimeout()) {
      options.setScheduleToStartTimeout(toJavaDuration(activity.getScheduleToStartTimeout()));
    }
    if (activity.hasHeartbeatTimeout()) {
      options.setHeartbeatTimeout(toJavaDuration(activity.getHeartbeatTimeout()));
    }
    if (activity.hasRetryPolicy()) {
      options.setRetryOptions(KitchenSinkWorkflowImpl.buildRetryOptions(activity.getRetryPolicy()));
    }
    return options;
  }

  static ActivityDispatch nameAndArgs(KitchenSink.ExecuteActivityAction act) {
    String type;
    List<Object> args = new ArrayList<>();
    if (act.hasGeneric()) {
      type = act.getGeneric().getType();
      for (io.temporal.api.common.v1.Payload payload : act.getGeneric().getArgumentsList()) {
        args.add(new RawValue(payload));
      }
    } else if (act.hasDelay()) {
      type = "delay";
      args.add(act.getDelay());
    } else if (act.hasPayload()) {
      type = "payload";
      KitchenSink.ExecuteActivityAction.PayloadActivity payload = act.getPayload();
      byte[] inputData = new byte[payload.getBytesToReceive()];
      for (int i = 0; i < inputData.length; i++) {
        inputData[i] = (byte) (i % 256);
      }
      args.add(inputData);
      args.add(payload.getBytesToReturn());
    } else if (act.hasClient()) {
      type = "client";
      args.add(act.getClient());
    } else if (act.hasRetryableError()) {
      type = "retryable_error";
      args.add(act.getRetryableError());
    } else if (act.hasTimeout()) {
      type = "timeout";
      args.add(act.getTimeout());
    } else if (act.hasHeartbeat()) {
      type = "heartbeat";
      args.add(act.getHeartbeat());
    } else if (act.hasNoop()) {
      type = "noop";
    } else {
      throw ApplicationFailure.newNonRetryableFailure(
          "Unsupported activity type: " + act.getActivityTypeCase(), "UnsupportedOperation");
    }
    return new ActivityDispatch(type, args);
  }
}
