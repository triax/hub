# frozen_string_literal: true

require 'minitest/autorun'
require 'tmpdir'
require 'fileutils'
require 'open3'
require_relative 'notification-release'

class NotificationReleaseTest < Minitest::Test
  PROJECT = 'example-only'
  COMMON = { 'project' => PROJECT, 'channel_name' => 'test', 'team' => 'T00000000',
             'channel' => 'C00000000', 'bot_user' => 'U00000000', 'leads' => %w[U00000001 U00000002] }.freeze
  DM = COMMON.merge('instagram_id' => '123456789', 'instagram_username' => 'example.team',
                    'bucket' => 'example-dev-notifications', 'mode' => 'check').freeze
  BOOK = COMMON.merge('spreadsheet' => 's' * 44).freeze
  TOKENS = { 'SLACK_BOT_USER_OAUTH_TOKEN' => 'example', 'OPENAI_API_KEY' => 'test' }.freeze

  def setup
    @env = { 'HUB_DM_MODE' => 'check', 'HUB_RECRUIT_MODE' => 'check',
             'INSTAGRAM_DM_CONFIG_JSON' => DM.to_json, 'RECRUIT_REMINDER_CONFIG_JSON' => BOOK.to_json,
             'HUB_DM_SHA256' => Digest::SHA256.hexdigest(DM.to_json),
             'HUB_RECRUIT_SHA256' => Digest::SHA256.hexdigest(BOOK.to_json) }
  end

  def release(stage, env = @env)
    Dir.mktmpdir do |dir|
      FileUtils.mkdir_p("#{dir}/scripts")
      FileUtils.cp(Dir['scripts/cron.*.fragment.yaml'], "#{dir}/scripts")
      FileUtils.cp(%w[app.yaml app.dev.yaml cron.yaml], dir)
      Dir.chdir(dir) do
        suffix = stage == 'dev' ? '.dev' : ''
        secrets = "secrets#{suffix}.yaml"
        File.write(secrets, YAML.dump('env_variables' => TOKENS))
        NotificationRelease.prepare(stage, PROJECT, env)
        return [YAML.safe_load(File.read("app#{suffix}.yaml")), YAML.safe_load(File.read(secrets)).fetch('env_variables'),
                YAML.safe_load(File.read('cron.yaml')).fetch('cron')]
      end
    end
  end

  def test_cron
    original = YAML.safe_load(File.read('cron.yaml')).fetch('cron')
    %w[off check live].repeated_permutation(4) do |dm, book, dev_dm, dev_book|
      app, vars, jobs = release('prod', @env.merge('INSTAGRAM_DM_CONFIG_JSON' => DM.merge('mode' => dm).to_json,
                                                  'HUB_DM_MODE' => dm, 'HUB_RECRUIT_MODE' => book,
                                                  'HUB_DEV_DM_MODE' => dev_dm, 'HUB_DEV_RECRUIT_MODE' => dev_book))
      assert_equal "#{PROJECT}@appspot.gserviceaccount.com", app['service_account']
      assert_equal original, jobs.shift(original.length)
      assert_equal dm != 'off', vars.key?('INSTAGRAM_DM_CONFIG_JSON')
      assert_equal book != 'off', vars.key?('RECRUIT_REMINDER_CONFIG_JSON')
      assert_equal dm == 'live', vars.key?('INSTAGRAM_DM_STOP_CHANNEL')
      expected = []
      [['default', '/tasks/', dm, book], ['dev', '/tasks/dev/', dev_dm, dev_book]].each do |target, base, ig, ledger|
        dm_base = ig == 'check' ? base + 'check/' : base
        expected << [target, dm_base + 'recruit/instagram-dm/sync', 'every 2 minutes'] unless ig == 'off'
        next if ledger == 'off'
        base += 'check/' if ledger == 'check'
        { 'week' => 'every monday 09:00', 'meal' => 'everyday 12:00', 'eve' => 'everyday 18:00',
          'follow' => 'everyday 19:00', 'summary' => 'every monday 18:00' }.each do |path, schedule|
          expected << [target, base + (path == 'summary' ? 'recruit/' : 'recruit/remind/') + path, schedule]
        end
      end
      assert_equal expected.sort, jobs.map { |job| job.values_at('target', 'url', 'schedule') }.sort
    end
  end

  def test_dev
    app, vars, jobs = release('dev')
    assert_equal "hub-dev@#{PROJECT}.iam.gserviceaccount.com", app['service_account']
    assert_equal 'dev', vars['HUB_NOTIFICATION_SERVICE']
    assert_equal YAML.safe_load(File.read('cron.yaml'))['cron'], jobs
    assert_raises(ArgumentError) { release('dev', @env.merge('INSTAGRAM_DM_CONFIG_JSON' => DM.merge('bucket' => 'prod-state').to_json)) }
    assert_raises(ArgumentError) { release('dev', @env.merge('RECRUIT_REMINDER_CONFIG_JSON' => BOOK.merge('spreadsheet' => 'p' * 44).to_json)) }
    dev = File.read('.github/workflows/gae-deploy-dev.yml')
    refute_match(/deploy .*cron\.yaml|APP_SECRETS_PROD_YAML|CONFIG_JSON \}\}/, dev)
    assert_includes dev, 'notification-release.rb dev'
  end

  def test_live_requires_explicit_mode
    live = @env.merge('INSTAGRAM_DM_CONFIG_JSON' => DM.merge('mode' => 'live').to_json)
    assert_raises(ArgumentError) { release('prod', live) }
    assert_raises(ArgumentError) { release('prod', live.merge('HUB_DM_MODE' => '', 'INSTAGRAM_DM_ENABLED' => 'true')) }
    _, vars, = release('prod', live.merge('HUB_DM_MODE' => 'live'))
    assert_equal DM['channel'], vars['INSTAGRAM_DM_STOP_CHANNEL']
    assert_equal DM['bot_user'], vars['INSTAGRAM_DM_STOP_BOT']
  end

  def test_unregistered_secret_blocks_live
    script = File.expand_path('notification-release.rb', __dir__)
    Dir.mktmpdir do |dir|
      File.write("#{dir}/gcloud", "#!/bin/sh\necho called > checked\necho DISABLED\n")
      File.chmod(0o700, "#{dir}/gcloud")
      output, status = Open3.capture2e(@env.merge('PATH' => "#{dir}:/usr/bin:/bin", 'HUB_DM_MODE' => 'live'),
                                     RbConfig.ruby, script, 'prod', PROJECT, chdir: dir)
      assert File.exist?("#{dir}/checked")
      refute status.success?
      refute_includes output, DM['instagram_id']
      assert_includes output, '通知の配備設定が不正'
    end
  end

  def test_reject_bad_configuration
    [DM.merge('team' => 'bad'), DM.merge('project' => 'other'), DM.merge('leads' => ['U00000000'] * 2),
     DM.merge('token' => 'test'), DM.merge('bucket' => 'a/b')].each do |bad|
      assert_raises(ArgumentError) { release('prod', @env.merge('INSTAGRAM_DM_CONFIG_JSON' => bad.to_json)) }
    end
    assert_raises(ArgumentError) { release('prod', @env.merge('RECRUIT_REMINDER_CONFIG_JSON' => BOOK.to_json.sub('{', '{"team":"T00000000",'))) }
    assert_raises(ArgumentError) { NotificationRelease.cron(@env, 'cron' => [{ 'url' => '/tasks/recruit/remind/week' }]) }
    [{}, TOKENS.merge('OPENAI_API_KEY' => ''), TOKENS.merge('HUB_DM_MODE' => 'live'),
     TOKENS.merge('SLACK_BOT_USER_OAUTH_TOKEN' => "bad\n")].each do |bad|
      assert_raises(ArgumentError) { NotificationRelease.configure(@env, PROJECT, false, bad) }
    end
    vars = TOKENS.reject { |key, _| key == 'OPENAI_API_KEY' }
    NotificationRelease.configure(@env.merge('HUB_DM_MODE' => 'off'), PROJECT, false, vars)
    assert_equal BOOK, JSON.parse(vars.fetch('RECRUIT_REMINDER_CONFIG_JSON'))
  end
end
