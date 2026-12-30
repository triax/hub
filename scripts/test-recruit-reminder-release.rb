# frozen_string_literal: true

require 'minitest/autorun'
require 'open3'
require 'rbconfig'
require 'tmpdir'
require_relative 'recruit-reminder-release'

class ReminderReleaseTest < Minitest::Test
  ROOT = File.expand_path('..', __dir__)
  CONFIG = {
    'project' => 'example-only', 'spreadsheet' => 's' * 44, 'team' => 'T00000000',
    'channel' => 'C00000000', 'channel_name' => 'reminder_test', 'bot_user' => 'U00000000',
    'leads' => %w[U00000001 W00000002]
  }.freeze

  def setup
    @tmp = Dir.mktmpdir
    @stage = File.join(@tmp, 'stage')
    @repo = File.join(@tmp, 'checkout')
    Dir.mkdir(@stage, 0o700)
    %w[cmd/recruit-reminder server/recruitreminder scripts].each do |dir|
      FileUtils.mkdir_p(File.join(@repo, dir))
    end
    Dir.chdir(@repo) do
      %w[cron.yaml scripts/cron.reminder.fragment.yaml].each { |f| FileUtils.cp(File.join(ROOT, f), f) }
      %w[go.mod go.sum main.go cmd/recruit-reminder/main.go server/recruitreminder/worker.go
         server/recruitreminder/worker_test.go server/recruitreminder/local.txt].each { |f| File.write(f, f) }
      File.write('secrets.yaml', YAML.dump('env_variables' => {
        'SLACK_BOT_USER_OAUTH_TOKEN' => 'dummy-slack', 'OPENAI_API_KEY' => 'dummy-openai',
        'OTHER' => 'never-copy-this'
      }))
      @original = File.read('cron.yaml')
    end
  end

  def teardown
    FileUtils.remove_entry_secure(@tmp)
  end

  def prepare(config = CONFIG, stage = @stage)
    Dir.chdir(@repo) { ReminderRelease.prepare(stage, CONFIG['project'], JSON.generate(config)) }
  end

  def test_service_isolated_from_main_application
    prepare
    Dir.chdir(@stage) do
      files = Dir.glob('**/*').select { |f| File.file?(f) }.sort
      assert_equal %w[app.yaml go.mod go.sum main.go server/recruitreminder/worker.go], files
      assert_equal 'cmd/recruit-reminder/main.go', File.read('main.go')
      assert_equal 0o600, File.stat('app.yaml').mode & 0o777
      app = YAML.safe_load(File.read('app.yaml'))
      assert_equal 'go126', app['runtime']
      assert_equal 'standard', app['env']
      assert_equal 'recruit-reminder', app['service']
      assert_equal 'recruit-writer@example-only.iam.gserviceaccount.com', app['service_account']
      assert_equal [{ 'url' => '/tasks/recruit/.+', 'script' => 'auto', 'login' => 'admin' }], app['handlers']
      assert_equal({
        'SLACK_BOT_USER_OAUTH_TOKEN' => 'dummy-slack', 'OPENAI_API_KEY' => 'dummy-openai',
        'RECRUIT_REMINDER_CONFIG_JSON' => JSON.generate(CONFIG)
      }, app['env_variables'])
      refute_includes File.read('app.yaml'), 'never-copy-this'
    end
  end

  def test_optional_openai_key_is_omitted_when_not_configured
    [{}, { 'OPENAI_API_KEY' => nil }, { 'OPENAI_API_KEY' => '' }].each do |optional|
      env = { 'SLACK_BOT_USER_OAUTH_TOKEN' => 'dummy-slack' }.merge(optional)
      File.write(File.join(@repo, 'secrets.yaml'), YAML.dump('env_variables' => env))
      File.write(File.join(@repo, 'cron.yaml'), @original)
      Dir.mktmpdir do |empty|
        prepare(CONFIG, empty)
        vars = YAML.safe_load(File.read(File.join(empty, 'app.yaml'))).fetch('env_variables')
        assert_equal %w[RECRUIT_REMINDER_CONFIG_JSON SLACK_BOT_USER_OAUTH_TOKEN], vars.keys.sort
        assert_equal 'dummy-slack', vars['SLACK_BOT_USER_OAUTH_TOKEN']
      end
    end
  end

  def test_missing_slack_or_malformed_credentials_fail_closed
    invalid = [{}, { 'SLACK_BOT_USER_OAUTH_TOKEN' => '' }, { 'SLACK_BOT_USER_OAUTH_TOKEN' => 'not valid' }]
    [false, 42, [], 'contains space', "contains\nnewline", 'foo:bar'].each do |bad|
      invalid << { 'SLACK_BOT_USER_OAUTH_TOKEN' => 'dummy-slack', 'OPENAI_API_KEY' => bad }
    end
    invalid.each do |env|
      File.write(File.join(@repo, 'secrets.yaml'), YAML.dump('env_variables' => env))
      assert_raises(ArgumentError) { prepare }
      assert Dir.empty?(@stage)
      assert_equal @original, File.read(File.join(@repo, 'cron.yaml'))
    end
  end

  def test_cron_overlay_keeps_existing_jobs_and_targets_only_worker
    prepare
    output = File.read(File.join(@repo, 'cron.yaml'))
    assert output.start_with?(@original)
    original = YAML.safe_load(@original).fetch('cron')
    all = YAML.safe_load(output).fetch('cron')
    assert_equal original, all.take(original.length)
    extra = all.drop(original.length)
    assert_equal 5, extra.size
    assert extra.all? { |j| j['target'] == 'recruit-reminder' && j['timezone'] == 'Asia/Tokyo' }
    assert_equal({
      '/tasks/recruit/week' => 'every monday 09:00',
      '/tasks/recruit/meal' => 'everyday 12:00',
      '/tasks/recruit/eve' => 'everyday 18:00',
      '/tasks/recruit/follow' => 'everyday 19:00',
      '/tasks/recruit/summary' => 'every monday 18:00'
    }, extra.map { |j| [j.fetch('url'), j.fetch('schedule')] }.to_h)

    Dir.mktmpdir do |empty|
      assert_raises(ArgumentError) { prepare(CONFIG, empty) }
    end
    assert_equal output, File.read(File.join(@repo, 'cron.yaml'))
  end

  def test_invalid_input_rejected_before_writing
    [
      { 'unknown' => 'secret' }, { 'project' => 'another-project' }, { 'team' => 'invalid' },
      { 'spreadsheet' => 's' * 121 }, { 'channel' => 'D00000000' }, { 'channel_name' => '#channel' },
      { 'bot_user' => nil }, { 'leads' => 'invalid' }, { 'leads' => ['U00000001'] },
      { 'leads' => %w[U00000001 U00000001] }, { 'leads' => %w[U00000001 U00000000] }
    ].each { |change| assert_raises(ArgumentError) { prepare(CONFIG.merge(change)) } }
    assert_raises(ArgumentError) { prepare(CONFIG.reject { |k, _| k == 'team' }) }
    duplicate = JSON.generate(CONFIG).sub('{', '{"team":"T11111111",')
    assert_raises(ArgumentError) { ReminderRelease.validate_config(duplicate, CONFIG['project']) }
    assert Dir.empty?(@stage)
    assert_equal @original, File.read(File.join(@repo, 'cron.yaml'))
  end

  def test_rejects_local_or_nonprivate_stage_and_symlinks
    Dir.mktmpdir('stage', @repo) { |inside| assert_raises(ArgumentError) { prepare(CONFIG, inside) } }
    File.chmod(0o755, @stage)
    assert_raises(ArgumentError) { prepare }
    File.chmod(0o700, @stage)
    File.symlink(File.join(@repo, 'secrets.yaml'), File.join(@repo, 'server/recruitreminder/link.go'))
    assert_raises(ArgumentError) { prepare }
    refute File.exist?(File.join(@stage, 'app.yaml'))
    assert_equal @original, File.read(File.join(@repo, 'cron.yaml'))
  end

  def test_failed_release_never_echoes_bad_inputs
    bad = 'private-data-do-not-log'
    ['{"extra":"' + bad, JSON.generate(CONFIG)].each do |raw|
      File.write(File.join(@repo, 'secrets.yaml'), "env_variables:\n  OPENAI_API_KEY: #{bad}\n")
      out, err, status = Open3.capture3(
        { 'RECRUIT_REMINDER_CONFIG_JSON' => raw }, RbConfig.ruby,
        File.join(ROOT, 'scripts/recruit-reminder-release.rb'), @stage, CONFIG['project'], chdir: @repo
      )
      refute status.success?
      assert_empty out
      assert_includes err, 'Reminder release setup failed'
      refute_includes err, bad
      refute_includes err, CONFIG['project']
      assert Dir.empty?(@stage)
      assert_equal @original, File.read(File.join(@repo, 'cron.yaml'))
    end
  end
end
