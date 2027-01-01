# frozen_string_literal: true

require 'json'
require 'yaml'
require 'digest'
require 'open3'

# 既存Hubの配備直前にだけ実行する。Cron全体の配備は本番が担当する。
module NotificationRelease
  USER_ID = /\A[UW][A-Z0-9]{8,13}\z/
  COMMON = {
    'project' => /\A[a-z][a-z0-9-]{4,28}[a-z0-9]\z/,
    'team' => /\AT[A-Z0-9]{8,13}\z/,
    'channel_name' => /\A[a-z0-9_-]{1,80}\z/,
    'channel' => /\A[CG][A-Z0-9]{8,13}\z/,
    'bot_user' => USER_ID,
  }.freeze
  DM = COMMON.merge(
    'instagram_id' => /\A[1-9][0-9]{0,24}\z/,
    'instagram_username' => /\A[a-zA-Z0-9._]{1,30}\z/,
    'bucket' => /\A[a-z0-9][a-z0-9-]{1,61}[a-z0-9]\z/,
    'mode' => /\A(?:check|live)\z/
  ).freeze
  RECRUIT = COMMON.merge('spreadsheet' => /\A[a-zA-Z0-9_-]{20,120}\z/).freeze
  CONFIG = { 'DM' => 'INSTAGRAM_DM_CONFIG_JSON', 'RECRUIT' => 'RECRUIT_REMINDER_CONFIG_JSON' }.freeze

  class UniqueFields < Hash
    def []=(key, value)
      raise ArgumentError if key?(key)
      super
    end
  end

  module_function

  def validate_config(raw, project, feature)
    fields = feature == 'DM' ? DM : RECRUIT
    config = JSON.parse(raw, object_class: UniqueFields, allow_duplicate_key: false)
    raise ArgumentError unless config.is_a?(Hash) && config.keys.sort == (fields.keys + ['leads']).sort
    fields.each do |field, format|
      raise ArgumentError unless config[field].is_a?(String) && format.match?(config[field])
    end
    leads = config['leads']
    raise ArgumentError unless config['project'] == project && leads.is_a?(Array) && leads.length == 2 &&
                               leads.uniq.length == 2 && !leads.include?(config['bot_user']) &&
                               leads.all? { |id| id.is_a?(String) && USER_ID.match?(id) }
    config
  rescue JSON::ParserError
    raise ArgumentError
  end

  def mode(env, key)
    value = env.fetch(key, '')
    raise ArgumentError unless %w[off check live].include?(value) || (key.start_with?('HUB_DEV_') && value.empty?)
    value.empty? ? 'off' : value
  end

  def configure(env, project, dev, vars)
    service = dev ? 'dev' : 'default'
    reserved = CONFIG.values + %w[HUB_NOTIFICATION_SERVICE HUB_DM_MODE HUB_RECRUIT_MODE INSTAGRAM_DM_STOP_CHANNEL INSTAGRAM_DM_STOP_BOT]
    raise ArgumentError unless (vars.keys & reserved).empty?
    vars['HUB_NOTIFICATION_SERVICE'] = service
    CONFIG.each do |feature, key|
      setting = "HUB_#{feature}_MODE"
      selected = env.fetch(setting, '')
      next if dev && selected.empty?
      next if mode(env, setting) == 'off'

      raw = env.fetch(key)
      # DEVの承認済み架空データと一致する設定だけを使う。PRODの設定は読み込まない。
      raise ArgumentError if dev && Digest::SHA256.hexdigest(raw) != env.fetch("HUB_#{feature}_SHA256")
      config = validate_config(raw, project, feature)
      %w[SLACK_BOT_USER_OAUTH_TOKEN OPENAI_API_KEY].each do |token|
        value = vars[token]
        next if token == 'OPENAI_API_KEY' && feature == 'RECRUIT' && (value.nil? || value == '')
        raise ArgumentError unless value.is_a?(String) && /\A[A-Za-z0-9._~-]+\z/.match?(value)
      end
      if feature == 'DM'
        raise ArgumentError unless config['mode'] == selected
        if selected == 'live'
          vars['INSTAGRAM_DM_STOP_CHANNEL'] = config['channel']
          vars['INSTAGRAM_DM_STOP_BOT'] = config['bot_user']
        end
      end
      vars[key] = JSON.generate(config)
      vars[setting] = selected
    end
  end

  def cron(env, original)
    jobs = original.fetch('cron')
    raise ArgumentError if jobs.any? { |j| j.fetch('url').match?(%r{\A/tasks/(dev/)?(check/)?(recruit|instagram-dm)/}) ||
                                            %w[instagram-dm recruit-reminder].include?(j['target']) }
    { 'DM' => 'instagram-dm', 'RECRUIT' => 'reminder' }.each do |feature, name|
      fragment = YAML.safe_load(File.read("scripts/cron.#{name}.fragment.yaml"))
      %w[default dev].each do |service|
        dev = service == 'dev'
        selected = mode(env, dev ? "HUB_DEV_#{feature}_MODE" : "HUB_#{feature}_MODE")
        next if selected == 'off'
        prefix = dev ? '/tasks/dev/' : '/tasks/'
        label = dev ? 'DEV ' : ''
        if selected == 'check'
          prefix += 'check/'
          label += '接続確認 '
        end
        fragment.each do |job|
          url = job.fetch('url')
          raise ArgumentError unless url.start_with?('/tasks/') && !job.key?('target')
          jobs << job.merge('url' => url.sub('/tasks/', prefix),
                            'target' => service, 'description' => label + job.fetch('description'))
        end
      end
    end
    original
  end

  def prepare(stage, project, env)
    raise ArgumentError unless %w[dev prod].include?(stage) && COMMON['project'].match?(project)
    dev = stage == 'dev'
    suffix = dev ? '.dev' : ''
    app_path = "app#{suffix}.yaml"
    secrets_path = "secrets#{suffix}.yaml"
    files = [app_path, secrets_path]
    files << 'cron.yaml' unless dev
    raise ArgumentError unless files.all? { |f| File.file?(f) && !File.symlink?(f) }
    app = YAML.safe_load(File.read(app_path))
    raise ArgumentError unless app.fetch('service') == (dev ? 'dev' : 'default')
    app['service_account'] = dev ? "hub-dev@#{project}.iam.gserviceaccount.com" : "#{project}@appspot.gserviceaccount.com"
    secrets = YAML.safe_load(File.read(secrets_path))
    configure(env, project, dev, secrets.fetch('env_variables'))
    jobs = cron(env, YAML.safe_load(File.read('cron.yaml'))) unless dev
    File.write(secrets_path, YAML.dump(secrets))
    File.write(app_path, YAML.dump(app))
    File.write('cron.yaml', YAML.dump(jobs)) unless dev
  end
end

if $PROGRAM_NAME == __FILE__
  begin
    stage, project = ARGV
    # 未登録の認証情報を待つ状態では配信版を配備しない。値自体は取得しない。
    if ENV['HUB_DM_MODE'] == 'live'
      secret = stage == 'dev' ? 'instagram-dm-token-dev' : 'instagram-dm-token'
      state, status = Open3.capture2('gcloud', 'secrets', 'versions', 'describe', 'latest',
                                    "--secret=#{secret}", "--project=#{project}", '--format=value(state)')
      raise ArgumentError unless status.success? && state.strip == 'ENABLED'
    end
    NotificationRelease.prepare(stage, project, ENV)
  rescue StandardError
    abort '通知の配備設定が不正です。環境・承認モード・接続先を確認してください。'
  end
end
