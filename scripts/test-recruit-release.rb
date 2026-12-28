# frozen_string_literal: true

# No GCP, Slack or Drive access. No source checkout is modified.
require 'tmpdir'
require 'fileutils'
require 'json'
require 'yaml'
require 'open3'
require 'rbconfig'

def test_release(mode)
  root = File.expand_path('..', __dir__)
  Dir.mktmpdir('recruit-config-') do |dir|
    FileUtils.mkdir_p(File.join(dir, 'scripts'))
    %w[cron.yaml scripts/cron.recruit.fragment.yaml].each do |file|
      FileUtils.cp(File.join(root, file), File.join(dir, file))
    end
    input = { 'team' => 'T01', 'channel' => 'C01', 'channels' => %w[C01 C02 C03 C04],
              'spreadsheet' => 'dummy-workbook-1234567890', 'queue' => 'recruit', 'state_backend' => 'sheets-v1' }
    values = { 'SLACK_SIGNING_SECRET' => 'fake-signature',
               'SLACK_BOT_USER_OAUTH_TOKEN' => 'fake-slack', 'OPENAI_API_KEY' => 'fake-model',
               'CLOUD_TASKS_LOCATION' => 'example-region', 'CLOUD_TASKS_QUEUE' => 'focus',
               'UNRELATED_KEY' => 'keep-on-hub' }
    input['channels'][-1] = 'C01' if mode == :repeat
    input['channel'] = 'C05' if mode == :wrong_source
    values.delete('SLACK_SIGNING_SECRET') if mode == :no_signature
    values['CLOUD_TASKS_QUEUE'] = 'recruit' if mode == :collision
    input['spreadsheet'] = 'bad' if mode == :sheet
    input.delete('state_backend') if mode == :missing_backend
    input['state_backend'] = '' if mode == :empty_backend
    input['state_backend'] = 'datastore' if mode == :old_backend
    input['database'] = 'recruit-prod' if mode == :mixed_backend
    values['RECRUIT_DATABASE_ID'] = 'recruit-prod' if mode == :hub_db
    values['RECRUIT_STATE_BACKEND'] = 'sheets-v1' if mode == :hub_backend
    values['RECRUIT_SHEET_ID'] = input['spreadsheet'] if mode == :hub_ledger
    Dir.chdir(dir) do
      fragment = 'scripts/cron.recruit.fragment.yaml'
      File.write(fragment, File.read(fragment).sub('target: default', 'target: recruit')) if mode == :bypass_queue
      File.write(fragment, File.read(fragment).sub('09:00', '08:00')) if mode == :wrong_time
      File.write('secrets.yaml', YAML.dump('env_variables' => values))
      original_hub = File.read('secrets.yaml')
      original = File.read('cron.yaml')
      env = { 'RECRUIT_PROD_CONFIG_JSON' => JSON.generate(input) }
      out, status = Open3.capture2e(env, RbConfig.ruby, File.join(root, 'scripts/recruit-release.rb'))
      raise 'credential in output' if out.include?('fake-')
      if mode == :valid
        raise 'valid configuration failed' unless status.success?
        hub = YAML.safe_load(File.read('secrets.yaml')).fetch('env_variables')
        worker = YAML.safe_load(File.read('secrets.recruit.yaml')).fetch('env_variables')
        jobs = YAML.safe_load(File.read('cron.yaml')).fetch('cron')
        raise unless hub['HUB_RECRUIT_MODE'] == 'production' && !hub.key?('RECRUIT_SHEET_ID')
        raise if hub.key?('RECRUIT_DATABASE_ID') || hub.key?('RECRUIT_STATE_BACKEND') || worker.key?('RECRUIT_DATABASE_ID')
        raise unless worker['RECRUIT_STATE_BACKEND'] == 'sheets-v1'
        raise unless worker['RECRUIT_QUEUE'] == input['queue'] && worker['RECRUIT_QUEUE'] == hub['RECRUIT_QUEUE']
        raise unless worker['HUB_RECRUIT_MODE'] == 'worker' && worker['RECRUIT_SHEET_ID'] == input['spreadsheet']
        raise if worker.key?('SLACK_SIGNING_SECRET') || worker.key?('UNRELATED_KEY')
        raise unless jobs[0...-1] == YAML.safe_load(original)['cron']
        raise unless jobs.last.values_at('url', 'target', 'schedule', 'timezone') ==
                     ['/tasks/recruit/daily', 'default', 'everyday 09:00', 'Asia/Tokyo']
      else
        raise if status.success? || File.exist?('secrets.recruit.yaml') || File.read('cron.yaml') != original
        raise unless File.read('secrets.yaml') == original_hub
      end
    end
  end
end

modes = %i[valid repeat wrong_source no_signature collision sheet missing_backend empty_backend old_backend
           mixed_backend hub_db hub_backend hub_ledger bypass_queue wrong_time]
modes.each { |mode| test_release(mode) }
puts "Recruit release configuration checked (#{modes.size} cases)"
