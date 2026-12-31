# frozen_string_literal: true

# 本番リリース用の一時ディレクトリに、通知に必要なファイルだけを集める。
# Meta のトークンは実行時に Secret Manager で取得するため、ここでは扱わない。
require 'fileutils'
require 'json'
require 'yaml'

module InstagramDMRelease
  SERVICE = 'instagram-dm'
  CONFIG = 'INSTAGRAM_DM_CONFIG_JSON'
  ENDPOINT = '/tasks/instagram-dm/sync'
  USER_ID = /\A[UW][A-Z0-9]{8,13}\z/
  FIELDS = {
    'project' => /\A[a-z][a-z0-9-]{4,28}[a-z0-9]\z/,
    'team' => /\AT[A-Z0-9]{8,13}\z/,
    'channel_name' => /\A[a-z0-9_-]{1,80}\z/,
    'channel' => /\A[CG][A-Z0-9]{8,13}\z/,
    'bot_user' => USER_ID,
    'instagram_id' => /\A[1-9][0-9]{0,24}\z/,
    'instagram_username' => /\A[a-zA-Z0-9._]{1,30}\z/,
    'bucket' => /\A[a-z0-9][a-z0-9-]{1,61}[a-z0-9]\z/,
    'mode' => /\A(?:check|live)\z/
  }.freeze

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
    config
  end

  def cron_overlay
    original = File.read('cron.yaml')
    jobs = YAML.safe_load(original).fetch('cron')
    raise ArgumentError if jobs.any? { |job| job.fetch('url').start_with?('/tasks/instagram-dm/') || job['target'] == SERVICE }
    extra = File.read('scripts/cron.instagram-dm.fragment.yaml')
    scheduled = YAML.safe_load(extra)
    raise ArgumentError unless scheduled.is_a?(Array) && scheduled.length == 1 &&
                               scheduled.first.values_at('url', 'target', 'schedule') == [ENDPOINT, SERVICE, 'every 2 minutes']
    updated = original + "\n" + extra
    raise ArgumentError unless YAML.safe_load(updated).fetch('cron') == jobs + scheduled
    updated
  end

  # 既存の Slack Bot が停止コマンドを雑談として扱わないための設定。
  # 本番 Hub の既存の値や引用符、コメントはそのまま残す。
  def hub_overlay(original, config)
    keys = { 'INSTAGRAM_DM_STOP_CHANNEL' => config['channel'], 'INSTAGRAM_DM_STOP_BOT' => config['bot_user'] }
    expected = YAML.safe_load(original)
    env = expected.fetch('env_variables')
    raise ArgumentError if keys.keys.any? { |key| env.key?(key) }
    return unless config['mode'] == 'live'

    blocks = Psych.parse(original).root.children.each_slice(2).select { |key, _| key.value == 'env_variables' }
    raise ArgumentError unless blocks.length == 1
    block = blocks.first.last
    raise ArgumentError unless block.is_a?(Psych::Nodes::Mapping) && block.style == Psych::Nodes::Mapping::BLOCK
    addition = keys.map { |key, id| "#{' ' * block.start_column}#{key}: '#{id}'\n" }.join
    updated = original.lines.insert(block.start_line, addition).join
    env.merge!(keys)
    raise ArgumentError unless YAML.safe_load(updated) == expected
    updated
  end

  def prepare(stage, project, raw)
    stage = File.realpath(stage)
    root = File.realpath('.')
    raise ArgumentError if stage == root || stage.start_with?(root + '/')
    raise ArgumentError unless Dir.empty?(stage) && (File.stat(stage).mode & 0o777) == 0o700

    sources = Dir['server/instagramdm/*.go'].reject { |file| file.end_with?('_test.go') }
    raise ArgumentError if sources.empty?
    sources.concat(%w[go.mod go.sum cmd/instagram-dm/main.go])
    (sources + %w[secrets.yaml cron.yaml scripts/cron.instagram-dm.fragment.yaml]).each do |file|
      raise ArgumentError unless File.file?(file) && File.realpath(file) == File.join(root, file)
    end

    config = validate_config(raw, project)
    vars = { CONFIG => JSON.generate(config) }
    original = File.read('secrets.yaml')
    env = YAML.safe_load(original).fetch('env_variables')
    %w[SLACK_BOT_USER_OAUTH_TOKEN OPENAI_API_KEY].each do |key|
      value = env[key]
      raise ArgumentError unless value.is_a?(String) && /\A[A-Za-z0-9._~-]+\z/.match?(value)
      vars[key] = value
    end
    hub = hub_overlay(original, config)
    jobs = cron_overlay
    app = {
      'runtime' => 'go126', 'env' => 'standard', 'service' => SERVICE,
      'service_account' => "#{SERVICE}@#{project}.iam.gserviceaccount.com",
      'handlers' => [{ 'url' => ENDPOINT, 'script' => 'auto', 'login' => 'admin' }],
      'env_variables' => vars
    }

    FileUtils.mkdir_p(File.join(stage, 'server/instagramdm'))
    sources.each do |file|
      FileUtils.cp(file, File.join(stage, file == 'cmd/instagram-dm/main.go' ? 'main.go' : file))
    end
    File.open(File.join(stage, 'app.yaml'), 'wx', 0o600) { |f| f.write(YAML.dump(app)) }
    File.write('secrets.yaml', hub) if hub
    File.write('cron.yaml', jobs)
  end
end

if $PROGRAM_NAME == __FILE__
  begin
    InstagramDMRelease.prepare(ARGV.fetch(0), ARGV.fetch(1), ENV.fetch(InstagramDMRelease::CONFIG))
  rescue StandardError
    # YAML・JSON の例外には秘密の値を含む行が表示されることがある。
    abort 'Instagram DM release setup failed. Check the project, configuration, credentials and staging directory.'
  end
end
