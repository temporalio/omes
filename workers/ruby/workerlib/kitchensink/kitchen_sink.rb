require 'temporalio/workflow'
require 'temporalio/workflow/definition'
require 'temporalio/cancellation'
require 'temporalio/priority'
require 'json'

# Google::Protobuf::Map does not implement empty?.
# rubocop:disable Style/ZeroLengthPredicate
require_relative '../../protos/kitchen_sink_pb'
require_relative 'activity_dispatch'

KS = Temporal::Omes::KitchenSink
KITCHEN_SINK_NEXUS_SERVICE = 'kitchen-sink'.freeze

# rubocop:disable Metrics/ClassLength
class KitchenSinkWorkflow < Temporalio::Workflow::Definition
  workflow_name 'kitchenSink'
  workflow_arg_hint KS::WorkflowInput
  workflow_result_hint Temporalio::Converters::RawValue

  def initialize
    super
    @action_set_queue = []
    @workflow_state = KS::WorkflowState.new
    @signal_tracking_ready = false
    @expected_signal_ids = []
    @received_signal_ids = []
    @pending_actions = []
  end

  def execute(input = nil)
    Temporalio::Workflow.logger.debug('Started kitchen sink workflow')
    @on_cancel = input&.on_cancel

    if input
      @expected_signal_ids = input.expected_signal_ids.to_a
      @expected_signal_ids = (1..input.expected_signal_count).to_a if @expected_signal_ids.empty?
      @received_signal_ids = input.received_signal_ids.to_a
    end
    @signal_tracking_ready = true

    initial_return_value = nil
    if input&.initial_actions&.any?
      input.initial_actions.each do |action_set|
        return_value = handle_action_set(action_set)
        unless return_value.nil?
          initial_return_value = return_value
          break
        end
      end
    end

    unless initial_return_value.nil?
      wait_for_expected_signals
      return Temporalio::Converters::RawValue.new(initial_return_value)
    end

    loop do
      Temporalio::Workflow.wait_condition { !@action_set_queue.empty? }
      action_set = @action_set_queue.shift
      return_value = handle_action_set(action_set)
      unless return_value.nil?
        wait_for_expected_signals
        return Temporalio::Converters::RawValue.new(return_value)
      end
    end
  rescue Temporalio::Error => e
    raise unless @on_cancel && workflow_canceled?(e)

    finish_cancellation(e)
  end

  workflow_signal arg_hints: [KS::DoSignal::DoSignalActions]
  def do_actions_signal(signal_actions)
    Temporalio::Workflow.wait_condition { @signal_tracking_ready }
    signal_id = signal_actions.signal_id
    if signal_id.positive?
      return if @received_signal_ids.include?(signal_id)

      @received_signal_ids << signal_id
      @expected_signal_ids.delete(signal_id)
    end

    if signal_actions.variant == :do_actions_in_main
      @action_set_queue << signal_actions.do_actions_in_main
    else
      handle_action_set(signal_actions.do_actions)
    end
  rescue Temporalio::Error => e
    raise unless @on_cancel && workflow_canceled?(e)

    # Signal exceptions can close the workflow; leave cancellation cleanup to execute.
    nil
  end

  workflow_update arg_hints: [KS::DoActionsUpdate]
  def do_actions_update(actions_update)
    retval = handle_action_set(actions_update.do_actions)
    return Temporalio::Converters::RawValue.new(retval) unless retval.nil?

    @workflow_state
  end

  workflow_update_validator :do_actions_update
  def do_actions_update_validator(actions_update)
    if actions_update.respond_to?(:reject_me) && actions_update.reject_me
      raise Temporalio::Error::ApplicationError, 'Rejected'
    end
  end

  workflow_query result_hint: KS::WorkflowState
  def report_state(_input = nil)
    @workflow_state
  end

  private

  def workflow_canceled?(error)
    Temporalio::Workflow.cancellation.canceled? &&
      (Temporalio::Error.canceled?(error) ||
        (error.is_a?(Temporalio::Error::NexusOperationError) && error.cause.is_a?(Temporalio::Error::CanceledError)))
  end

  def finish_cancellation(error)
    result = run_cancel_cleanup
    unless @on_cancel.swallow_cancel
      raise(Temporalio::Error.canceled?(error) ? error : error.cause)
    end

    Temporalio::Converters::RawValue.new(result) unless result.nil?
  end

  def run_cancel_cleanup
    handle_action_set(@on_cancel.cleanup_actions, cancellation: Temporalio::Cancellation.new)
  rescue Temporalio::Error::Failure, Temporalio::Workflow::ContinueAsNewError
    raise if @on_cancel.swallow_cancel
  end

  def wait_for_expected_signals
    execution_timeout = Temporalio::Workflow.info.execution_timeout
    wait_timeout = execution_timeout&.positive? ? [execution_timeout - 10, 1].max : 60
    Temporalio::Workflow.timeout(wait_timeout) do
      Temporalio::Workflow.wait_condition do
        @expected_signal_ids.empty? && Temporalio::Workflow.all_handlers_finished?
      end
    end
  rescue Timeout::Error
    raise Temporalio::Error::ApplicationError, "missing signals: #{@expected_signal_ids.sort}"
  end

  def handle_action_set(action_set, cancellation: Temporalio::Workflow.cancellation)
    return nil if action_set.nil?

    if action_set.concurrent
      return_value = nil
      futures = action_set.actions.map do |action|
        Temporalio::Workflow::Future.new do
          result = handle_action(action, cancellation)
          return_value = result unless result.nil?
        end
      end
      Temporalio::Workflow.wait_condition(cancellation: cancellation) do
        futures.all?(&:done?) || futures.any?(&:failure?) || !return_value.nil?
      end
      futures.find(&:failure?)&.wait
      return_value
    else
      action_set.actions.each do |action|
        return_value = handle_action(action, cancellation)
        return return_value unless return_value.nil?
      end
      nil
    end
  end

  # rubocop:disable Metrics
  def handle_action(action, cancellation)
    case action.variant
    when :return_result
      return action.return_result.return_this
    when :return_error
      raise Temporalio::Error::ApplicationError, action.return_error.failure.message
    when :continue_as_new
      continued = action.continue_as_new
      unless continued.headers.size.zero?
        raise Temporalio::Error::ApplicationError, 'continue-as-new headers are unsupported'
      end

      # A queued continue-as-new can overtake signal handlers that are still
      # running. Let them finish before closing the current run.
      Temporalio::Workflow.wait_condition(cancellation: cancellation) { Temporalio::Workflow.all_handlers_finished? }

      args = continued.arguments.map { |a| Temporalio::Converters::RawValue.new(a) }
      raise Temporalio::Workflow::ContinueAsNewError.new(
        *args,
        workflow: continued.workflow_type.empty? ? 'kitchenSink' : continued.workflow_type,
        task_queue: continued.task_queue.empty? ? nil : continued.task_queue,
        run_timeout: duration_seconds(continued.workflow_run_timeout),
        task_timeout: duration_seconds(continued.workflow_task_timeout),
        retry_policy: ActivityDispatch.retry_policy_from_proto(continued.retry_policy),
        memo: raw_memo(continued.memo),
        search_attributes: decode_search_attributes(continued.search_attributes)
      )
    when :timer
      handle_awaitable_choice(
        ->(cancellation) { Temporalio::Workflow.sleep(action.timer.milliseconds / 1000.0, cancellation: cancellation) },
        action.timer.awaitable_choice,
        parent_cancellation: cancellation
      )
    when :exec_activity
      handle_awaitable_choice(
        ->(cancellation) { launch_activity(action.exec_activity, cancellation: cancellation) },
        action.exec_activity.awaitable_choice,
        parent_cancellation: cancellation
      )
    when :exec_child_workflow
      child_action = action.exec_child_workflow
      child_type = child_action.workflow_type.empty? ? 'kitchenSink' : child_action.workflow_type
      args = child_action.input.map { |a| Temporalio::Converters::RawValue.new(a) }

      raise Temporalio::Error::ApplicationError, 'child namespace and headers are unsupported' if
        !child_action.namespace.empty? || !child_action.headers.size.zero?

      handle_awaitable_choice(
        lambda { |cancellation|
          Temporalio::Workflow.start_child_workflow(
            child_type,
            *args,
            id: child_action.workflow_id.empty? ? Temporalio::Workflow.random.uuid : child_action.workflow_id,
            task_queue: child_action.task_queue.empty? ? nil : child_action.task_queue,
            execution_timeout: duration_seconds(child_action.workflow_execution_timeout),
            run_timeout: duration_seconds(child_action.workflow_run_timeout),
            task_timeout: duration_seconds(child_action.workflow_task_timeout),
            retry_policy: ActivityDispatch.retry_policy_from_proto(child_action.retry_policy),
            memo: raw_memo(child_action.memo),
            search_attributes: decode_search_attributes(child_action.search_attributes),
            cancellation: cancellation,
            result_hint: Temporalio::Converters::RawValue
          )
        },
        child_action.awaitable_choice,
        parent_cancellation: cancellation,
        after_started_fn: ->(task, _) { task.wait },
        after_completed_fn: ->(task) { task.wait.result }
      )
    when :send_signal
      signal_action = action.send_signal
      unless signal_action.headers.size.zero?
        raise Temporalio::Error::ApplicationError, 'signal headers are unsupported'
      end

      handle = Temporalio::Workflow.external_workflow_handle(
        signal_action.workflow_id,
        run_id: signal_action.run_id.empty? ? nil : signal_action.run_id
      )
      args = signal_action.arg.nil? ? [] : [Temporalio::Converters::RawValue.new(signal_action.arg)]
      handle_awaitable_choice(
        lambda { |cancellation|
          handle.signal(signal_action.signal_name, *args, cancellation: cancellation)
        },
        signal_action.awaitable_choice,
        parent_cancellation: cancellation
      )
    when :cancel_workflow
      cancel_action = action.cancel_workflow
      handle = Temporalio::Workflow.external_workflow_handle(
        cancel_action.workflow_id,
        run_id: cancel_action.run_id.empty? ? nil : cancel_action.run_id
      )
      handle.cancel
    when :set_patch_marker
      marker = action.set_patch_marker
      if marker.deprecated
        Temporalio::Workflow.deprecate_patch(marker.patch_id)
        was_patched = true
      else
        was_patched = Temporalio::Workflow.patched(marker.patch_id)
      end
      return handle_action(marker.inner_action, cancellation) if was_patched
    when :set_workflow_state
      @workflow_state = action.set_workflow_state
    when :await_workflow_state
      target_key = action.await_workflow_state.key
      target_value = action.await_workflow_state.value
      Temporalio::Workflow.wait_condition(cancellation: cancellation) do
        @workflow_state.kvs.to_h.fetch(target_key, nil) == target_value
      end
    when :upsert_memo
      memo = action.upsert_memo.upserted_memo
      Temporalio::Workflow.upsert_memo(raw_memo(memo.fields)) unless memo.nil? || memo.fields.size.zero?
    when :upsert_search_attributes
      updates = action.upsert_search_attributes.search_attributes.map do |k, v|
        search_attribute_key(k).value_set(JSON.parse(v.data))
      end
      Temporalio::Workflow.upsert_search_attributes(*updates)
    when :nested_action_set
      return handle_action_set(action.nested_action_set, cancellation: cancellation)
    when :nexus_operation
      handle_nexus_operation(action.nexus_operation, cancellation)
    when :await_pending_actions
      @pending_actions.each { |task, completed| completed.call(task) }
      @pending_actions.clear
    else
      raise Temporalio::Error::ApplicationError, "unrecognized action: #{action}"
    end

    nil
  end
  # rubocop:enable Metrics

  # Ruby SDK 1.13.0 supports workflow Nexus callers (create_nexus_client / start_operation)
  # but does not yet ship native Nexus service handlers (worker initializes SDK Core with
  # enable_nexus: false). Cross-worker Nexus caller tests run against a Go handler worker.
  def handle_nexus_operation(nexus_op, cancellation)
    client = Temporalio::Workflow.create_nexus_client(
      endpoint: nexus_op.endpoint,
      service: KITCHEN_SINK_NEXUS_SERVICE
    )
    input = nexus_op.input || KS::NexusOperationRequest.new
    expected = nexus_op.expected_output

    handle_awaitable_choice(
      lambda { |cancellation|
        client.start_operation(
          nexus_op.operation,
          input,
          cancellation: cancellation
        )
      },
      nexus_op.awaitable_choice,
      parent_cancellation: cancellation,
      after_started_fn: ->(task, _) { task.wait },
      after_completed_fn: lambda { |task|
        result = task.wait.result
        if expected
          expected_val = Temporalio::Workflow.payload_converter.from_payload(expected)
          if result != expected_val
            raise Temporalio::Error::ApplicationError,
                  "Nexus operation output mismatch: expected #{expected_val.inspect}, got #{result.inspect}"
          end
        end
      },
      after_canceled_fn: ->(task) { task.wait.result }
    )
  end

  def launch_activity(exec_activity, cancellation:)
    act_type, args = ActivityDispatch.name_and_args(exec_activity)
    unless exec_activity.headers.size.zero?
      raise Temporalio::Error::ApplicationError, 'activity headers are unsupported'
    end

    options = {
      cancellation: cancellation,
      schedule_to_close_timeout: ActivityDispatch.duration_or_nil(exec_activity, :schedule_to_close_timeout),
      start_to_close_timeout: ActivityDispatch.duration_or_nil(exec_activity, :start_to_close_timeout),
      schedule_to_start_timeout: ActivityDispatch.duration_or_nil(exec_activity, :schedule_to_start_timeout)
    }.compact

    retry_policy = ActivityDispatch.retry_policy_from_proto(exec_activity.retry_policy)
    options[:retry_policy] = retry_policy if retry_policy

    if exec_activity.locality == :is_local
      raise Temporalio::Error::ApplicationError, 'local activity priority is unsupported' if
        !exec_activity.priority.nil? || !exec_activity.fairness_key.empty?

      Temporalio::Workflow.execute_local_activity(act_type, *args, **options)
    else
      options[:priority] = Temporalio::Priority.new(
        priority_key: exec_activity.priority&.priority_key,
        fairness_key: exec_activity.fairness_key.empty? ? nil : exec_activity.fairness_key,
        fairness_weight: exec_activity.fairness_weight.zero? ? nil : exec_activity.fairness_weight
      )

      ht = ActivityDispatch.duration_or_nil(exec_activity, :heartbeat_timeout)
      options[:heartbeat_timeout] = ht if ht
      options[:task_queue] = exec_activity.task_queue unless exec_activity.task_queue.empty?
      if exec_activity.locality == :remote
        options[:cancellation_type] = convert_cancel_type(exec_activity.remote.cancellation_type)
        options[:disable_eager_execution] = exec_activity.remote.do_not_eagerly_execute
      end

      Temporalio::Workflow.execute_activity(act_type, *args, **options)
    end
  end

  def handle_awaitable_choice(
    start_fn,
    choice,
    parent_cancellation:,
    after_started_fn: method(:brief_wait),
    after_completed_fn: method(:wait_task_complete),
    after_canceled_fn: nil
  )
    if choice.nil? || choice.condition.nil?
      after_completed_fn.call(Temporalio::Workflow::Future.new do
        start_fn.call(parent_cancellation)
      end)
      return
    end

    cancel_wait_fn = after_canceled_fn || after_completed_fn
    cancellation, cancel = Temporalio::Cancellation.new(parent_cancellation)
    case choice.condition
    when :abandon
      Temporalio::Workflow::Future.new { start_fn.call(cancellation) }
    when :cancel_before_started
      cancel.call
      task = Temporalio::Workflow::Future.new { start_fn.call(cancellation) }
      wait_for_requested_cancellation(task, cancel_wait_fn)
    when :cancel_after_started
      task = Temporalio::Workflow::Future.new { start_fn.call(cancellation) }
      after_started_fn.call(task, cancellation)
      cancel.call
      wait_for_requested_cancellation(task, cancel_wait_fn)
    when :cancel_after_completed
      task = Temporalio::Workflow::Future.new { start_fn.call(cancellation) }
      after_completed_fn.call(task)
      cancel.call
    when :wait_finish
      after_completed_fn.call(Temporalio::Workflow::Future.new { start_fn.call(cancellation) })
    when :wait_started
      task = Temporalio::Workflow::Future.new { start_fn.call(cancellation) }
      after_started_fn.call(task, cancellation)
      @pending_actions << [task, after_completed_fn]
    else
      raise Temporalio::Error::ApplicationError, "unrecognized awaitable choice: #{choice.condition}"
    end
  end

  def brief_wait(_task, cancellation)
    Temporalio::Workflow.sleep(0.001, cancellation: cancellation)
  end

  def wait_task_complete(task)
    task.wait
  end

  def wait_for_requested_cancellation(task, wait_fn = method(:wait_task_complete))
    wait_fn.call(task)
  rescue Temporalio::Error::CanceledError
    nil
  rescue Temporalio::Error::ActivityError, Temporalio::Error::ChildWorkflowError,
         Temporalio::Error::NexusOperationError => e
    raise unless e.cause.is_a?(Temporalio::Error::CanceledError)
  end

  def convert_cancel_type(ctype)
    case ctype
    when :TRY_CANCEL then Temporalio::Workflow::ActivityCancellationType::TRY_CANCEL
    when :WAIT_CANCELLATION_COMPLETED then Temporalio::Workflow::ActivityCancellationType::WAIT_CANCELLATION_COMPLETED
    when :ABANDON then Temporalio::Workflow::ActivityCancellationType::ABANDON
    else raise Temporalio::Error::ApplicationError, "Unknown cancellation type #{ctype}"
    end
  end

  def duration_seconds(duration)
    return nil if duration.nil?

    duration.seconds + (duration.nanos / 1_000_000_000.0)
  end

  def raw_memo(fields)
    return nil if fields.size.zero?

    fields.each_with_object({}) do |(key, payload), memo|
      memo[key] = if payload.data.empty? && payload.metadata.size.zero?
                    nil
                  else
                    Temporalio::Converters::RawValue.new(payload)
                  end
    end
  end

  def search_attribute_key(name)
    type = case name
           when 'KS_Keyword', 'OmesExecutionID' then Temporalio::SearchAttributes::IndexedValueType::KEYWORD
           when 'KS_Int' then Temporalio::SearchAttributes::IndexedValueType::INTEGER
           else raise Temporalio::Error::ApplicationError, "unsupported search attribute: #{name}"
           end
    Temporalio::SearchAttributes::Key.new(name, type)
  end

  def decode_search_attributes(fields)
    return nil if fields.size.zero?

    values = fields.each_with_object({}) do |(name, payload), attrs|
      attrs[search_attribute_key(name)] = JSON.parse(payload.data)
    end
    Temporalio::SearchAttributes.new(values)
  end
end
# rubocop:enable Metrics/ClassLength
# rubocop:enable Style/ZeroLengthPredicate
