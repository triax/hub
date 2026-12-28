# frozen_string_literal: true

# Run on a fresh CI checkout only. Never log any YAML, credentials or user IDs.
require 'yaml'
require 'json'

def check(ok, field)
  abort("Recruit release: check #{field}") unless ok
end

begin
  File.umask(0o077)
  hub = YAML.safe_load(File.read('secrets.yaml'))
  config = JSON.parse(ENV.fetch('RECRUIT_PROD_CONFIG_JSON'))
  env = hub.fetch('env_variables')
  check(env.is_a?(Hash) && config.is_a?(Hash), 'configuration')
  check(!env.key?('HUB_RECRUIT_MODE'), 'remove HUB_RECRUIT_MODE from existing Hub secret')
  check(!env.key?('RECRUIT_DATABASE_ID'), 'do not set RECRUIT_DATABASE_ID on Hub')
  check(!env.key?('RECRUIT_STATE_BACKEND'), 'do not set RECRUIT_STATE_BACKEND on Hub')
  check(!config.key?('database') && config['state_backend'] == 'sheets-v1', 'select sheets-v1 and remove database')
  team, ch, roles, book, queue = config.values_at('team', 'channel', 'channels', 'spreadsheet', 'queue')
  check(team.is_a?(String) && team.match?(/\AT[A-Z0-9]+\z/), 'team')
  check(roles.is_a?(Array) && roles.uniq.length == 4 && roles.length == 4 &&
        roles.include?(ch) && roles.all? { |c| c.is_a?(String) && c.match?(/\A[CG][A-Z0-9]+\z/) }, 'channels')
  check(book.is_a?(String) && book.match?(/\A[A-Za-z0-9_-]{20,}\z/), 'spreadsheet')
  check(queue.is_a?(String) && queue.match?(/\Arecruit[-a-z0-9]*\z/) &&
        queue != env['CLOUD_TASKS_QUEUE'], 'dedicated queue')
  %w[SLACK_SIGNING_SECRET SLACK_BOT_USER_OAUTH_TOKEN OPENAI_API_KEY CLOUD_TASKS_LOCATION].each do |key|
    check(env[key].is_a?(String) && !env[key].strip.empty?, key)
  end
  shared = { 'RECRUIT_TEAM_ID' => team, 'RECRUIT_REVIEW_CHANNEL' => ch, 'RECRUIT_QUEUE' => queue }
  worker = shared.merge('HUB_RECRUIT_MODE' => 'worker', 'RECRUIT_SHEET_ID' => book,
                        'RECRUIT_STATE_BACKEND' => config.fetch('state_backend'),
                        'RECRUIT_EXEC_CHANNEL_IDS' => roles.join(','),
                        'SLACK_BOT_USER_OAUTH_TOKEN' => env['SLACK_BOT_USER_OAUTH_TOKEN'],
                        'OPENAI_API_KEY' => env['OPENAI_API_KEY'])
  check(!env.key?('RECRUIT_SHEET_ID'), 'do not set RECRUIT_SHEET_ID on Hub')
  env.merge!(shared).merge!('HUB_RECRUIT_MODE' => 'production')
  cron = File.read('cron.yaml')
  fragment = File.read('scripts/cron.recruit.fragment.yaml')
  daily = YAML.safe_load(cron + "\n" + fragment)['cron'].last
  check(!cron.include?('/tasks/recruit/daily') &&
        daily.values_at('url', 'target', 'schedule', 'timezone') ==
        ['/tasks/recruit/daily', 'default', 'everyday 09:00', 'Asia/Tokyo'], 'cron.yaml')
  File.open('secrets.recruit.yaml', 'wx', 0o600) { |f| f.write(YAML.dump('env_variables' => worker)) }
  File.write('secrets.yaml', YAML.dump(hub))
  File.write('cron.yaml', cron + "\n" + fragment)
rescue StandardError
  # Parser exceptions may include snippets of secret material.
  abort('Recruit release: invalid input or output file')
end
