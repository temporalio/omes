# frozen_string_literal: true

require 'securerandom'
require 'temporalio/api'
require 'temporalio/client'
require_relative 'activity_dispatch'

# rubocop:disable Metrics/ClassLength
class ClientActionExecutor
  KITCHEN_SINK_NEXUS_SERVICE = 'kitchen-sink'
  OPERATOR_STATE_WAIT_TIMEOUT = 15.0

  def initialize(client, workflow_id, task_queue, err_on_unimplemented: false)
    @client = client
    @workflow_id = workflow_id
    @workflow_type = 'kitchenSink'
    @task_queue = task_queue
    @err_on_unimplemented = err_on_unimplemented
  end

  def execute_client_sequence(client_seq)
    client_seq.action_sets.each do |action_set|
      execute_client_action_set(action_set)
    end
    nil
  end

  private

  def execute_client_action_set(action_set)
    run_id = @client.workflow_handle(@workflow_id).describe.run_id if action_set.wait_for_current_run_to_finish_at_end
    if action_set.concurrent
      threads = action_set.actions.map do |action|
        Thread.new { execute_client_action(action) }
      end
      threads.each(&:join)
      threads.each(&:value)
    else
      action_set.actions.each { |action| execute_client_action(action) }
    end

    wait = action_set.wait_at_end
    sleep(wait.seconds + (wait.nanos / 1_000_000_000.0)) unless wait.nil?
    if run_id
      begin
        @client.workflow_handle(@workflow_id, run_id: run_id).result(follow_runs: false)
      rescue Temporalio::Error::WorkflowContinuedAsNewError
        nil
      end
    end
  end

  def execute_client_action(action)
    case action.variant
    when :do_signal
      execute_signal_action(action.do_signal)
    when :do_update
      execute_update_action(action.do_update)
    when :do_query
      execute_query_action(action.do_query)
    when :do_describe
      handle = @client.workflow_handle(@workflow_id)
      handle.describe
    when :do_cancel
      execute_cancel_action(action.do_cancel)
    when :nested_actions
      execute_client_action_set(action.nested_actions)
    when :do_standalone_nexus_operation
      execute_standalone_nexus_operation(action.do_standalone_nexus_operation)
    when :do_standalone_activity
      execute_standalone_activity(action.do_standalone_activity)
    when :do_standalone_activity_operator_commands
      execute_standalone_activity_operator_commands(action.do_standalone_activity_operator_commands)
    else
      raise 'Client action must have a recognized variant'
    end
  end

  def execute_cancel_action(cancel)
    if cancel.reason.empty?
      @client.workflow_handle(@workflow_id).cancel
    else
      @client.workflow_service.request_cancel_workflow_execution(
        Temporalio::Api::WorkflowService::V1::RequestCancelWorkflowExecutionRequest.new(
          namespace: @client.namespace,
          workflow_execution: Temporalio::Api::Common::V1::WorkflowExecution.new(workflow_id: @workflow_id),
          identity: @client.connection.identity,
          request_id: SecureRandom.uuid,
          reason: cancel.reason
        ),
        rpc_options: Temporalio::Client::RPCOptions.new(override_retry: true)
      )
    end
  end

  def execute_standalone_activity(standalone)
    raise 'DoStandaloneActivity.activity is required' if standalone.activity.nil?

    handle = start_standalone_activity(standalone.activity, id: "standalone-#{@workflow_id}-#{SecureRandom.uuid}")
    handle.result
  end

  def start_standalone_activity(act, id:)
    raise 'standalone activity headers are unsupported' if act.headers.size.positive?

    act_type, args = ActivityDispatch.name_and_args(act)
    @client.start_activity(
      act_type, *args,
      id: id,
      task_queue: act.task_queue.empty? ? @task_queue : act.task_queue,
      schedule_to_close_timeout: ActivityDispatch.duration_or_nil(act, :schedule_to_close_timeout),
      schedule_to_start_timeout: ActivityDispatch.duration_or_nil(act, :schedule_to_start_timeout),
      start_to_close_timeout: ActivityDispatch.duration_or_nil(act, :start_to_close_timeout),
      heartbeat_timeout: ActivityDispatch.duration_or_nil(act, :heartbeat_timeout),
      retry_policy: ActivityDispatch.retry_policy_from_proto(act.retry_policy)
    )
  end

  def execute_standalone_activity_operator_commands(command)
    raise 'DoStandaloneActivityOperatorCommands.activity is required' if command.activity.nil?

    handle = start_standalone_activity(
      command.activity,
      id: "standalone-activity-operator-#{SecureRandom.uuid}"
    )
    begin
      started = wait_for_activity_state(handle) { |d| activity_running_and_started?(d) }
      case command.command_type
      when :COMMAND_TYPE_PAUSE
        handle.pause('omes operator command')
        wait_for_activity_state(handle) do |d|
          d.status == Temporalio::Client::ActivityExecutionStatus::PAUSED &&
            d.run_state == Temporalio::Client::PendingActivityState::PAUSED
        end
        handle.unpause(reason: 'omes operator command')
        wait_for_activity_state(handle) { |d| activity_running_and_started?(d) }
      when :COMMAND_TYPE_RESET
        previous_started = started.last_started_time
        # Ruby SDK 1.13.0 does not expose ActivityHandle#reset, so issue ResetActivityExecution directly.
        @client.workflow_service.reset_activity_execution(
          Temporalio::Api::WorkflowService::V1::ResetActivityExecutionRequest.new(
            namespace: @client.namespace,
            activity_id: handle.id,
            run_id: handle.run_id || '',
            identity: 'omes',
            resource_id: "activity:#{handle.id}",
            request_id: SecureRandom.uuid,
            reset_heartbeat: true
          )
        )
        wait_for_activity_state(handle) do |d|
          activity_running_and_started?(d) &&
            !d.last_started_time.nil? &&
            (previous_started.nil? || d.last_started_time > previous_started)
        end
      when :COMMAND_TYPE_UPDATE
        updated = handle.update_options(
          Temporalio::Client::ActivityOptions::HEARTBEAT_TIMEOUT.value_set(4.0)
        )
        unless (updated.heartbeat_timeout.to_f - 4.0).abs < 1e-6
          raise "activity heartbeat timeout update returned #{updated.heartbeat_timeout.inspect}, want 4.0"
        end
      else
        raise "unsupported standalone activity operator command type: #{command.command_type}"
      end
      handle.result
    rescue StandardError
      begin
        handle.terminate('omes operator command cleanup')
      rescue StandardError
        nil
      end
      raise
    end
  end

  def activity_running_and_started?(description)
    description.status == Temporalio::Client::ActivityExecutionStatus::RUNNING &&
      description.run_state == Temporalio::Client::PendingActivityState::STARTED
  end

  def wait_for_activity_state(handle, timeout: OPERATOR_STATE_WAIT_TIMEOUT)
    deadline = Process.clock_gettime(Process::CLOCK_MONOTONIC) + timeout
    loop do
      description = handle.describe
      return description if yield(description)

      unless [
        Temporalio::Client::ActivityExecutionStatus::RUNNING,
        Temporalio::Client::ActivityExecutionStatus::PAUSED
      ].include?(description.status)
        raise "standalone activity closed before expected operator state: status=#{description.status}"
      end

      if Process.clock_gettime(Process::CLOCK_MONOTONIC) >= deadline
        raise 'timed out waiting for standalone activity state ' \
              "(last status=#{description.status}, run_state=#{description.run_state})"
      end

      sleep(0.1)
    end
  end

  # Ruby SDK 1.13.0 does not expose a high-level standalone Nexus client, so issue
  # StartNexusOperationExecution and PollNexusOperationExecution via workflow_service.
  def execute_standalone_nexus_operation(standalone)
    operation = standalone.operation
    raise 'DoStandaloneNexusOperation.operation is required' if operation.nil?
    if operation.awaitable_choice&.condition &&
       operation.awaitable_choice.condition != :wait_finish
      raise 'standalone Nexus operation only supports wait_finish awaitable choice'
    end

    operation_id = "standalone-nexus-#{@workflow_id}-#{SecureRandom.uuid}"
    input_payload = @client.data_converter.to_payload(
      operation.input || Temporal::Omes::KitchenSink::NexusOperationRequest.new
    )
    start_resp = @client.workflow_service.start_nexus_operation_execution(
      Temporalio::Api::WorkflowService::V1::StartNexusOperationExecutionRequest.new(
        namespace: @client.namespace,
        identity: @client.connection.identity,
        request_id: SecureRandom.uuid,
        operation_id: operation_id,
        endpoint: operation.endpoint,
        service: KITCHEN_SINK_NEXUS_SERVICE,
        operation: operation.operation,
        input: input_payload,
        schedule_to_close_timeout: Google::Protobuf::Duration.new(seconds: 90)
      )
    )

    poll_req = Temporalio::Api::WorkflowService::V1::PollNexusOperationExecutionRequest.new(
      namespace: @client.namespace,
      operation_id: operation_id,
      run_id: start_resp.run_id,
      wait_stage: Temporalio::Api::Enums::V1::NexusOperationWaitStage::NEXUS_OPERATION_WAIT_STAGE_CLOSED
    )
    loop do
      poll_resp = @client.workflow_service.poll_nexus_operation_execution(
        poll_req,
        rpc_options: Temporalio::Client::RPCOptions.new(timeout: 60.0)
      )
      case poll_resp.outcome
      when :result
        expected = operation.expected_output
        if expected && poll_resp.result != expected
          raise "standalone Nexus output mismatch: expected #{expected.inspect}, got #{poll_resp.result.inspect}"
        end

        return nil
      when :failure
        raise @client.data_converter.from_failure(poll_resp.failure)
      end
    end
  end

  def execute_signal_action(signal)
    case signal.variant
    when :do_signal_actions
      signal_name = 'do_actions_signal'
      signal_args = [signal.do_signal_actions]
    when :custom
      signal_name = signal.custom.name
      signal_args = signal.custom.args.to_a
    else
      raise 'DoSignal must have a recognizable variant'
    end

    if signal.with_start
      start_op = Temporalio::Client::WithStartWorkflowOperation.new(
        @workflow_type, nil,
        id: @workflow_id, task_queue: @task_queue, id_conflict_policy: Temporalio::WorkflowIDConflictPolicy::USE_EXISTING
      )
      @client.signal_with_start_workflow(
        signal_name, *signal_args,
        start_workflow_operation: start_op
      )
    else
      handle = @client.workflow_handle(@workflow_id)
      handle.signal(signal_name, *signal_args)
    end
  end

  def execute_update_action(update)
    case update.variant
    when :do_actions
      update_name = 'do_actions_update'
      update_args = [update.do_actions]
    when :custom
      update_name = update.custom.name
      update_args = update.custom.args.to_a
    else
      raise 'DoUpdate must have a recognizable variant'
    end

    update_options = update.update_id.empty? ? {} : { id: update.update_id }
    update_options[:result_hint] = Temporal::Omes::KitchenSink::WorkflowState if update.variant == :do_actions
    begin
      result = if update.with_start
                 start_op = Temporalio::Client::WithStartWorkflowOperation.new(
                   @workflow_type, nil,
                   id: @workflow_id, task_queue: @task_queue, id_conflict_policy: Temporalio::WorkflowIDConflictPolicy::USE_EXISTING
                 )
                 @client.execute_update_with_start_workflow(
                   update_name, *update_args,
                   start_workflow_operation: start_op,
                   **update_options
                 )
               else
                 handle = @client.workflow_handle(@workflow_id)
                 handle.execute_update(update_name, *update_args, **update_options)
               end
    rescue StandardError
      raise unless update.failure_expected

      return
    end
    raise 'update succeeded although failure was expected' if update.failure_expected
    if update.variant == :do_actions && !result.is_a?(Temporal::Omes::KitchenSink::WorkflowState)
      raise 'do_actions update did not return WorkflowState'
    end
  end

  def execute_query_action(query)
    begin
      result = case query.variant
               when :report_state
                 handle = @client.workflow_handle(@workflow_id)
                 state = handle.query('report_state', nil, result_hint: Temporal::Omes::KitchenSink::WorkflowState)
                 unless state.is_a?(Temporal::Omes::KitchenSink::WorkflowState)
                   raise 'report_state query did not return WorkflowState'
                 end

                 state
               when :custom
                 handle = @client.workflow_handle(@workflow_id)
                 query_args = query.custom.args.to_a
                 handle.query(query.custom.name, *query_args)
               else
                 raise 'DoQuery must have a recognizable variant'
               end
    rescue StandardError
      raise unless query.failure_expected

      return
    end
    raise 'query succeeded although failure was expected' if query.failure_expected

    result
  end
end
# rubocop:enable Metrics/ClassLength
