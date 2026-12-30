# frozen_string_literal: true

# Run only in a fresh release checkout. The worker gets its own service account
# and source tree so Hub's other settings and data never enter its upload.
require 'fileutils'
require 'json'
require 'yaml'

module ReminderRelease
  SERVICE = 'recruit-reminder'
  CONFIG = 'RECRUIT_REMINDER_CONFIG_JSON'
  TOKENS = %w[SLACK_BOT_USER_OAUTH_TOKEN OPENAI_API_KEY].freeze
  USER_ID = /\A[UW][A-Z0-9]{8,13}\z/
  FIELDS = {
    'project' => /\A[a-z][a-z0-9-]{4,28}[a-z0-9]\z/,
    'spreadsheet' => /\A[a-zA-Z0-9_-]{20,120}\z/,
    'team' => /\AT[A-Z0-9]{8,13}\z/,
    'channel' => /\A[CG][A-Z0-9]{8,13}\z/,
    'channel_name' => /\A[a-z0-9_-]{1,80}\z/,
    'bot_user' => USER_ID
  }.freeze

  # Reject duplicate keys rather than letting the parser choose a destination.
  class UniqueFields < Hash
    def []=(key, value)
      raise ArgumentError if key?(key)
      super
    end
  end

  module_function

  def validate_config(raw, project)
    config = JSON.parse(raw, object_class: UniqueFields)
    raise ArgumentError unless config.is_a?(Hash) && config.keys.sort == (FIELDS.keys + ['leads']).sort
    FIELDS.each do |field, format|
      raise ArgumentError unless config[field].is_a?(String) && format.match?(config[field])
    end
    leads = config['leads']
    raise ArgumentError unless config['project'] == project && leads.is_a?(Array) && leads.length == 2 &&
                               leads.uniq.length == 2 && !leads.include?(config['bot_user']) &&
                               leads.all? { |id| id.is_a?(String) && USER_ID.match?(id) }
    JSON.generate(config)
  end

  def prepare(stage, project, raw)
    stage = File.realpath(stage)
    root = File.realpath('.')
    raise ArgumentError if stage == root || stage.start_with?(root + '/')
    raise ArgumentError unless Dir.empty?(stage) && (File.stat(stage).mode & 0o777) == 0o700

    vars = { CONFIG => validate_config(raw, project) }
    source = YAML.safe_load(File.read('secrets.yaml')).fetch('env_variables')
    TOKENS.each do |key|
      value = source[key]
      next if key == 'OPENAI_API_KEY' && (value.nil? || value == '')
      raise ArgumentError unless value.is_a?(String) && /\A[A-Za-z0-9._~-]+\z/.match?(value)
      vars[key] = value
    end
    app = {
      'runtime' => 'go126', 'env' => 'standard', 'service' => SERVICE,
      'service_account' => "recruit-writer@#{project}.iam.gserviceaccount.com",
      'handlers' => [{ 'url' => '/tasks/recruit/.+', 'script' => 'auto', 'login' => 'admin' }],
      'env_variables' => vars
    }

    original = File.read('cron.yaml')
    jobs = YAML.safe_load(original).fetch('cron')
    extra = File.read('scripts/cron.reminder.fragment.yaml')
    raise ArgumentError if jobs.any? { |job| job.fetch('url').start_with?('/tasks/recruit/') || job['target'] == SERVICE }
    updated = original + "\n" + extra
    raise ArgumentError unless YAML.safe_load(updated).fetch('cron') == jobs + YAML.safe_load(extra)

    sources = Dir['server/recruitreminder/*.go'].reject { |f| f.end_with?('_test.go') }
    raise ArgumentError if sources.empty?
    FileUtils.mkdir_p(File.join(stage, 'server/recruitreminder'))
    (sources + %w[go.mod go.sum cmd/recruit-reminder/main.go]).each do |file|
      raise ArgumentError unless File.file?(file) && File.realpath(file) == File.join(root, file)
      FileUtils.cp(file, File.join(stage, file == 'cmd/recruit-reminder/main.go' ? 'main.go' : file))
    end
    File.open(File.join(stage, 'app.yaml'), 'wx', 0o600) { |f| f.write(YAML.dump(app)) }
    File.write('cron.yaml', updated)
  end
end

if $PROGRAM_NAME == __FILE__
  begin
    ReminderRelease.prepare(ARGV.fetch(0), ARGV.fetch(1), ENV.fetch(ReminderRelease::CONFIG))
  rescue StandardError
    # Parsing exceptions can include the rejected secret or a private file path.
    abort 'Reminder release setup failed. Check the project, configuration, credentials and staging directory.'
  end
end
