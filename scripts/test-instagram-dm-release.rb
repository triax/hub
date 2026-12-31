# frozen_string_literal: true

require 'minitest/autorun'
require 'open3'
require 'rbconfig'
require 'tmpdir'
require_relative 'instagram-dm-release'
require_relative 'recruit-reminder-release'

class InstagramDMReleaseTest < Minitest::Test
  ROOT = File.expand_path('..', __dir__)
  CONFIG = {
    'project' => 'example-only', 'channel_name' => 'private-testing', 'team' => 'T00000000', 'channel' => 'C00000000', 'bot_user' => 'U00000000',
    'leads' => %w[U00000001 W00000002], 'instagram_id' => '123456789', 'instagram_username' => 'example.team',
    'bucket' => 'example-only-notifications', 'mode' => 'check'
  }.freeze

  def setup
    @tmp = Dir.mktmpdir
    @stage = File.join(@tmp, 'stage')
    @repo = File.join(@tmp, 'checkout')
    Dir.mkdir(@stage, 0o700)
    %w[cmd/instagram-dm cmd/recruit-reminder server/instagramdm server/recruitreminder scripts].each do |dir|
      FileUtils.mkdir_p(File.join(@repo, dir))
    end
    Dir.chdir(@repo) do
      %w[cron.yaml scripts/cron.instagram-dm.fragment.yaml scripts/cron.reminder.fragment.yaml].each do |file|
        FileUtils.cp(File.join(ROOT, file), file)
      end
      %w[go.mod go.sum main.go cmd/instagram-dm/main.go server/instagramdm/worker.go server/instagramdm/worker_test.go
         server/instagramdm/local.txt cmd/recruit-reminder/main.go server/recruitreminder/worker.go].each do |file|
        File.write(file, file)
      end
      @secrets = <<~YAML
        # preserve formatting
        env_variables:
          SLACK_BOT_USER_OAUTH_TOKEN: dummy-slack
          OPENAI_API_KEY: dummy-openai
          OTHER: "never-copy-this" # unrelated
          NESTED: |
            multi-line
            "value"
      YAML
      File.write('secrets.yaml', @secrets)
      @original = File.read('cron.yaml')
    end
  end

  def teardown
    FileUtils.remove_entry_secure(@tmp)
  end

  def prepare(config = CONFIG, stage = @stage)
    Dir.chdir(@repo) { InstagramDMRelease.prepare(stage, CONFIG['project'], JSON.generate(config)) }
  end

  def test_only_required_assets_and_secrets_reach_worker
    prepare
    Dir.chdir(@stage) do
      files = Dir.glob('**/*').select { |f| File.file?(f) }.sort
      assert_equal %w[app.yaml go.mod go.sum main.go server/instagramdm/worker.go], files
      assert_equal 'cmd/instagram-dm/main.go', File.read('main.go')
      assert_equal 0o600, File.stat('app.yaml').mode & 0o777
      app = YAML.safe_load(File.read('app.yaml'))
      assert_equal 'go126', app['runtime']
      assert_equal 'standard', app['env']
      assert_equal 'instagram-dm', app['service']
      assert_equal 'instagram-dm@example-only.iam.gserviceaccount.com', app['service_account']
      assert_equal [{ 'url' => '/tasks/instagram-dm/sync', 'script' => 'auto', 'login' => 'admin' }], app['handlers']
      assert_equal({
        'SLACK_BOT_USER_OAUTH_TOKEN' => 'dummy-slack', 'OPENAI_API_KEY' => 'dummy-openai',
        'INSTAGRAM_DM_CONFIG_JSON' => JSON.generate(CONFIG)
      }, app['env_variables'])
    end
    assert_equal @secrets, File.read(File.join(@repo, 'secrets.yaml'))
    assert_equal YAML.safe_load(@original)['cron'].length + 1, YAML.safe_load(File.read(File.join(@repo, 'cron.yaml')))['cron'].length
  end

  def test_live_only_injects_stop_route_and_preserves_reminders
    reminder = CONFIG.slice('project', 'team', 'channel', 'bot_user', 'leads')
                     .merge('channel_name' => 'reminders', 'spreadsheet' => 's' * 44)
    Dir.mktmpdir do |reminder_stage|
      Dir.chdir(@repo) do
        ReminderRelease.prepare(reminder_stage, CONFIG['project'], JSON.generate(reminder))
        before = File.read('cron.yaml')
        prepare(CONFIG.merge('mode' => 'live'))
        written = File.read('secrets.yaml')
        assert_equal @secrets, written.lines.reject { |line| line.include?('INSTAGRAM_DM_STOP_') }.join
        assert_equal YAML.safe_load(@secrets)['env_variables'].merge(
          'INSTAGRAM_DM_STOP_CHANNEL' => CONFIG['channel'], 'INSTAGRAM_DM_STOP_BOT' => CONFIG['bot_user']
        ), YAML.safe_load(written)['env_variables']
        assert File.read('cron.yaml').start_with?(before)
        jobs = YAML.safe_load(File.read('cron.yaml')).fetch('cron')
        assert_equal 5, jobs.count { |j| j['target'] == 'recruit-reminder' }
        assert_equal YAML.safe_load(before)['cron'], jobs[0...-1]
        assert_equal ['instagram-dm', '/tasks/instagram-dm/sync', 'every 2 minutes', 'Asia/Tokyo'],
                     jobs.last.values_at('target', 'url', 'schedule', 'timezone')
      end
    end
  end

  def test_bad_configuration_or_unexpected_fields_do_not_touch_release
    [
      { 'token' => 'sensitive' }, { 'mode' => 'test' }, { 'mode' => true }, { 'instagram_id' => 1234 },
      { 'instagram_id' => '../bad' }, { 'instagram_username' => '@wrong' }, { 'bucket' => 'invalid/prefix' },
      { 'team' => nil }, { 'channel' => 'D00000000' }, { 'project' => 'wrong-project' },
      { 'leads' => %w[W00000002 W00000002] }, { 'leads' => %w[U00000000 W00000002] }, { 'leads' => [] }
    ].each { |bad| assert_raises(ArgumentError) { prepare(CONFIG.merge(bad)) } }
    CONFIG.each_key { |key| assert_raises(ArgumentError) { prepare(CONFIG.reject { |k, _| k == key }) } }
    raw = JSON.generate(CONFIG).sub('{', '{"mode":"live",')
    assert_raises(ArgumentError) { InstagramDMRelease.validate_config(raw, CONFIG['project']) }
    assert Dir.empty?(@stage)
    assert_equal @original, File.read(File.join(@repo, 'cron.yaml'))
    assert_equal @secrets, File.read(File.join(@repo, 'secrets.yaml'))
  end

  def test_reserved_settings_and_missing_or_malformed_tokens_are_rejected
    [@secrets.sub('dummy-slack', ''), @secrets.sub('dummy-openai', 'invalid key'),
     @secrets.sub('dummy-openai', ''), @secrets + "  INSTAGRAM_DM_STOP_CHANNEL: C99999999\n"].each do |bad|
      File.write(File.join(@repo, 'secrets.yaml'), bad)
      assert_raises(ArgumentError) { prepare }
      assert Dir.empty?(@stage)
      assert_equal @original, File.read(File.join(@repo, 'cron.yaml'))
    end
  end

  def test_rejects_duplicate_cron_and_unexpected_fragment
    path = File.join(@repo, 'cron.yaml')
    other = File.join(@repo, 'scripts/cron.instagram-dm.fragment.yaml')
    duplicate = @original + "\n" + File.read(other)
    File.write(path, duplicate)
    assert_raises(ArgumentError) { prepare }
    assert_equal duplicate, File.read(path)
    File.write(path, @original)
    File.write(other, File.read(other).sub('every 2 minutes', 'every 1 minutes'))
    assert_raises(ArgumentError) { prepare }
    assert Dir.empty?(@stage)
  end

  def test_rejects_local_or_nonprivate_stage_and_symlinks
    Dir.mktmpdir('stage', @repo) { |inside| assert_raises(ArgumentError) { prepare(CONFIG, inside) } }
    File.chmod(0o755, @stage)
    assert_raises(ArgumentError) { prepare }
    File.chmod(0o700, @stage)
    File.symlink(File.join(@repo, 'secrets.yaml'), File.join(@repo, 'server/instagramdm/link.go'))
    assert_raises(ArgumentError) { prepare }
    assert Dir.empty?(@stage)
    assert_equal @original, File.read(File.join(@repo, 'cron.yaml'))
  end

  def test_invalid_secret_is_not_logged
    bad = 'never-show-config'
    out, err, status = Open3.capture3(
      { 'INSTAGRAM_DM_CONFIG_JSON' => '{"token":"' + bad }, RbConfig.ruby,
      File.join(ROOT, 'scripts/instagram-dm-release.rb'), @stage, CONFIG['project'], chdir: @repo
    )
    refute status.success?
    assert_empty out
    assert_includes err, 'Instagram DM release setup failed'
    refute_includes err, bad
    refute_includes err, CONFIG['project']
  end
end
