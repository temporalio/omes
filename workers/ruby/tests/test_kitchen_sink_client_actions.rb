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
end
