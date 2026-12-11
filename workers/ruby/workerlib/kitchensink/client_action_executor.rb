# frozen_string_literal: true

require 'securerandom'
require_relative 'activity_dispatch'

class ClientActionExecutor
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
    when :nested_actions
      execute_client_action_set(action.nested_actions)
    when :do_standalone_nexus_operation
      if @err_on_unimplemented
        raise Temporalio::Error::ApplicationError.new(
          'DoStandaloneNexusOperation is not supported',
          non_retryable: true
        )
      end
    when :do_standalone_activity
      execute_standalone_activity(action.do_standalone_activity)
    when :do_standalone_activity_operator_commands
      if @err_on_unimplemented
        raise Temporalio::Error::ApplicationError.new(
          'DoStandaloneActivityOperatorCommands is not supported',
          non_retryable: true
        )
      end
    else
      raise 'Client action must have a recognized variant'
    end
  end

  def execute_standalone_activity(standalone)
    raise 'DoStandaloneActivity.activity is required' if standalone.activity.nil?

    act = standalone.activity
    raise 'standalone activity headers are unsupported' if act.headers.size.positive?

    act_type, args = ActivityDispatch.name_and_args(act)
    @client.execute_activity(
      act_type, *args,
      id: "standalone-#{@workflow_id}-#{SecureRandom.uuid}",
      task_queue: act.task_queue.empty? ? @task_queue : act.task_queue,
      schedule_to_close_timeout: ActivityDispatch.duration_or_nil(act, :schedule_to_close_timeout),
      schedule_to_start_timeout: ActivityDispatch.duration_or_nil(act, :schedule_to_start_timeout),
      start_to_close_timeout: ActivityDispatch.duration_or_nil(act, :start_to_close_timeout),
      heartbeat_timeout: ActivityDispatch.duration_or_nil(act, :heartbeat_timeout),
      retry_policy: ActivityDispatch.retry_policy_from_proto(act.retry_policy)
    )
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
