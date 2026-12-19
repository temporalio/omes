# frozen_string_literal: true

require 'temporalio/client/interceptor'
require 'temporalio/converters/raw_value'
require 'temporalio/worker/interceptor'

# Google::Protobuf::Map does not implement empty?.
# rubocop:disable Style/ZeroLengthPredicate
module KitchenSinkHeadersInterceptor
  WORKFLOW_HEADERS_KEY = :kitchen_sink_outbound_headers
  CLIENT_HEADERS_KEY = :kitchen_sink_client_headers

  module_function

  def raw_headers(fields)
    return {} if fields.nil? || fields.size.zero?

    fields.each_with_object({}) do |(key, payload), headers|
      headers[key] = Temporalio::Converters::RawValue.new(payload)
    end
  end

  def with_workflow_headers(headers)
    return yield if headers.nil? || headers.empty?

    previous = Fiber[WORKFLOW_HEADERS_KEY]
    Fiber[WORKFLOW_HEADERS_KEY] = headers
    yield
  ensure
    Fiber[WORKFLOW_HEADERS_KEY] = previous unless headers.nil? || headers.empty?
  end

  def with_client_headers(headers)
    return yield if headers.nil? || headers.empty?

    previous = Thread.current[CLIENT_HEADERS_KEY]
    Thread.current[CLIENT_HEADERS_KEY] = headers
    yield
  ensure
    Thread.current[CLIENT_HEADERS_KEY] = previous unless headers.nil? || headers.empty?
  end

  class Workflow
    include Temporalio::Worker::Interceptor::Workflow

    def intercept_workflow(next_interceptor)
      Inbound.new(next_interceptor)
    end

    class Inbound < Temporalio::Worker::Interceptor::Workflow::Inbound
      def init(outbound)
        super(Outbound.new(outbound))
      end
    end

    class Outbound < Temporalio::Worker::Interceptor::Workflow::Outbound
      def execute_activity(input)
        super(apply_headers(input))
      end

      def execute_local_activity(input)
        super(apply_headers(input))
      end

      def start_child_workflow(input)
        super(apply_headers(input))
      end

      def signal_external_workflow(input)
        super(apply_headers(input))
      end

      private

      def apply_headers(input)
        pending = Fiber[WORKFLOW_HEADERS_KEY]
        return input if pending.nil? || pending.empty?

        merged = (input.headers || {}).merge(pending)
        input.with(headers: merged)
      end
    end
  end

  class Client
    include Temporalio::Client::Interceptor

    def intercept_client(next_interceptor)
      Outbound.new(next_interceptor)
    end

    class Outbound < Temporalio::Client::Interceptor::Outbound
      def start_activity(input)
        pending = Thread.current[CLIENT_HEADERS_KEY]
        return super if pending.nil? || pending.empty?

        merged = (input.headers || {}).merge(pending)
        super(input.with(headers: merged))
      end
    end
  end
end
# rubocop:enable Style/ZeroLengthPredicate
