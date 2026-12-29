require 'bundler/setup'
require 'minitest/autorun'
require_relative '../protos/kitchen_sink_pb'
require_relative '../workerlib/kitchensink/client_action_executor'

class KitchenSinkClientActionsTest < Minitest::Test
  KS = Temporal::Omes::KitchenSink

  class QueryHandle
    def initialize(result: nil, error: nil)
      @result = result
      @error = error
    end

    def query(*_args, **_kwargs)
      raise @error if @error

      @result
    end
  end

  class QueryClient
    def initialize(handle)
      @handle = handle
    end

    def workflow_handle(_id)
      @handle
    end
  end

  class CancelClient
    attr_reader :request, :workflow_id

    def initialize(error: nil)
      @error = error
    end

    def workflow_handle(id)
      @workflow_id = id
      self
    end

    def cancel
      raise @error if @error
    end

    def workflow_service
      self
    end

    def namespace
      'test-namespace'
    end

    def connection
      Struct.new(:identity).new('test-identity')
    end

    def request_cancel_workflow_execution(request, rpc_options:)
      @request = request
      @rpc_options = rpc_options
    end
  end

  def test_empty_client_sequence_returns_nil
    executor = ClientActionExecutor.new(QueryClient.new(nil), 'workflow', 'queue')
    assert_nil executor.execute_client_sequence(KS::ClientSequence.new)
  end

  def test_query_failure_expectation_is_checked
    query = KS::DoQuery.new(report_state: Temporalio::Api::Common::V1::Payloads.new, failure_expected: true)
    executor = ClientActionExecutor.new(QueryClient.new(QueryHandle.new(result: KS::WorkflowState.new)), 'workflow',
                                        'queue')
    error = assert_raises(RuntimeError) { executor.send(:execute_query_action, query) }
    assert_match(/succeeded although failure was expected/, error.message)

    executor = ClientActionExecutor.new(QueryClient.new(QueryHandle.new(error: 'query failed')), 'workflow', 'queue')
    assert_nil executor.send(:execute_query_action, query)
  end

  def test_cancel_passes_reason_and_workflow_id
    client = CancelClient.new
    run_cancel(client, reason: 'test reason')
    assert_equal 'test reason', client.request.reason
    assert_equal 'workflow', client.request.workflow_execution.workflow_id
    assert_equal 'test-namespace', client.request.namespace
    assert_equal 'test-identity', client.request.identity
    refute_empty client.request.request_id
  end

  def test_cancel_without_reason_targets_workflow_handle
    client = CancelClient.new
    run_cancel(client)
    assert_equal 'workflow', client.workflow_id
    assert_nil client.request
  end

  def test_cancel_propagates_client_failure
    client = CancelClient.new(error: 'cancel failed')
    error = assert_raises(RuntimeError) { run_cancel(client) }
    assert_equal 'cancel failed', error.message
  end

  private

  def run_cancel(client, reason: '')
    action = KS::ClientAction.new(do_cancel: KS::DoCancel.new(reason: reason))
    ClientActionExecutor.new(client, 'workflow', 'queue').execute_client_sequence(
      KS::ClientSequence.new(action_sets: [KS::ClientActionSet.new(actions: [action])])
    )
  end
end
