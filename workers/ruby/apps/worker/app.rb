# frozen_string_literal: true

require 'harness'
require 'temporalio/client'
require 'temporalio/worker'
require_relative '../../workerlib/kitchensink/activities'
require_relative '../../workerlib/kitchensink/headers_interceptor'
require_relative '../../workerlib/kitchensink/kitchen_sink'

module Apps
  module Worker
    module_function

    def app
      Harness::App.new(
        worker: method(:build_worker),
        client_factory: method(:build_client)
      )
    end

    def build_client(config)
      Temporalio::Client.connect(
        config.target_host,
        config.namespace,
        api_key: config.api_key,
        tls: config.tls,
        runtime: config.runtime,
        interceptors: [KitchenSinkHeadersInterceptor::Client.new]
      )
    end

    def build_worker(client, context)
      worker_kwargs = context.worker_kwargs.dup
      interceptors = Array(worker_kwargs.delete(:interceptors)) + [KitchenSinkHeadersInterceptor::Workflow.new]
      Temporalio::Worker.new(
        client: client,
        task_queue: context.task_queue,
        workflows: [KitchenSinkWorkflow],
        activities: [
          NoopActivity.new,
          DelayActivity.new,
          PayloadActivity.new,
          RetryableErrorActivity.new,
          TimeoutActivity.new,
          HeartbeatActivity.new,
          ClientActivity.new(client, err_on_unimplemented: context.err_on_unimplemented)
        ],
        interceptors: interceptors,
        logger: context.logger,
        **worker_kwargs
      )
    end
  end
end
