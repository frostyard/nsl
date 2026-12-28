"""Root-free checks for the acceptance probe's pure evidence logic and state script."""
from contextlib import redirect_stdout
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, call, patch

spec = importlib.util.spec_from_file_location('probe', Path(__file__).with_name('probe-machines.py'))
probe = importlib.util.module_from_spec(spec)
spec.loader.exec_module(probe)


def read(stdout, returncode=0, stderr=b''):
    return probe.Result(subprocess.CompletedProcess([], returncode, stdout, stderr), 0.25)


DNF_TIMEOUT = b'>>> Curl error (28): Timeout was reached for https://user:secret@mirror.invalid/pkg.rpm?token=private (IP: 192.0.2.1)\n'
DNF_FAILED = b'Failed to download packages\n Librepo error: Cannot download Packages/t/tzdata.rpm: All mirrors were tried\n'


class PackageProbe(unittest.TestCase):
    def setUp(self):
        self.p = Mock(spec=probe.Probe)
        self.log = io.StringIO()
        self.enterContext(redirect_stdout(self.log))

    def test_workload_install_retries_once_and_runs_the_remaining_checks(self):
        failed = read(DNF_TIMEOUT, 1, DNF_FAILED)
        for second, expected in ((read(b''), True), (failed, False)):
            with self.subTest(expected=expected):
                self.p.m.reset_mock()
                self.log.seek(0)
                self.log.truncate()
                self.p.m.side_effect = [failed, second, read(b'python3 jq podman gtk-lshw'), read(b''), read(b'', 1), read(b'0')]
                result = probe.check_packages(self.p, 'azure-4-0', {'family': 'rpm', 'distribution': 'azure'})
                self.assertEqual(result['pass'], expected)
                install = call('azure-4-0', 'sudo', '-n', 'dnf', 'install', '-y', 'python3', 'jq', 'podman', 'lshw-gui', timeout=1200)
                self.assertEqual(self.p.m.call_args_list[:2], [install, install])
                log = self.log.getvalue()
                self.assertEqual(log.count('retrying once'), 1)
                self.assertIn('workload install (exit 1): Failed to download packages', log)
                self.assertIn('Curl error (28)', log)
                for private in ('secret', 'private', 'mirror.invalid', '192.0.2.1'):
                    self.assertNotIn(private, log)

    def test_dnf_curl_reason_survives_queued_package_progress(self):
        # Azure DNF5 5.2.18.0, 16 packages queued against a loopback mirror that stalls on RPMs.
        # The capture replaces the loopback URL and trims trailing whitespace.
        stderr = (Path(__file__).resolve().parents[1]/'test/fixtures/dnf5-reinstall-timeout.stderr').read_bytes()
        stdout = (b'Package                       Arch   Version              Repository         Size\n'
                  b'Reinstalling:\n'
                  b' tzdata                       noarch 2025c-2.azl4        probe             1.6 MiB\n\n'
                  b'Transaction Summary:\n Reinstalling:      16 packages\n Replacing:         16 packages\n')
        failed = read(stdout, 1, stderr)
        self.p.m.return_value = failed
        result = probe.package_command(self.p, 'azure-4-0', 'time_zone reinstall', *probe.ZONE_DATA['rpm'], retry_dnf=True)
        self.assertIs(result, failed)
        self.assertEqual(self.p.m.call_count, 2)
        log = self.log.getvalue()
        for message in ('Curl error (28): Timeout was reached', 'Failed to download packages', 'Librepo error: Cannot download'):
            self.assertEqual(log.count(message), 2)
        for noise in ('Interrupted', 'Transaction Summary', 'mirror.invalid'):
            self.assertNotIn(noise, log)

    def test_zone_reinstall_retry_does_not_excuse_a_wrong_link(self):
        timeout = read(b'', 1, DNF_TIMEOUT + b'Failed to download metadata (baseurl: "http://mirror.invalid") '
                       b'for repository "probe": Usable URL not found\n')
        self.p.machines = []
        tries = iter((timeout, read(b'')))

        def machine_command(_, *args, **kwargs):
            if args == ('readlink', '/etc/localtime'):
                return read(b'/usr/share/zoneinfo/Asia/Tokyo')
            if args[0] == 'dnf':
                return next(tries)
            return read(b'')

        self.p.m.side_effect = machine_command
        with patch.object(probe.subprocess, 'run', return_value=Mock(stdout='')), patch.object(probe.os.path, 'islink', return_value=False):
            result = probe.check_tally(self.p, 'azure-4-0', {'family': 'rpm'}, 'image.tar.zst')['time_zone']
        reinstall = call('azure-4-0', 'dnf', 'reinstall', '-y', 'tzdata', root=True, timeout=900)
        self.assertEqual(self.p.m.call_args_list[-2:], [reinstall, reinstall])
        self.assertEqual(result['zone_data_install'], 0)
        self.assertFalse(result['pass'])
        self.assertIn('/etc/localtime does not match the host zone', self.log.getvalue())
        self.assertIn('time_zone reinstall (exit 1):', self.log.getvalue())

    def test_dnf_metalink_timeout_retries_without_an_all_mirrors_message(self):
        for summary in (b"Error: Failed to download metadata for repo 'fedora': ",
                        b'Failed to download metadata (metalink: "https://mirror.invalid/metalink") for repository "fedora": '):
            with self.subTest(summary=summary):
                failure = read(b'', 1, summary + b'Cannot prepare internal mirrorlist: Curl error (28): '
                               b'Timeout was reached for https://mirror.invalid/metalink')
                success = read(b'')
                self.p.m.reset_mock()
                self.p.m.side_effect = [failure, success]
                result = probe.package_command(self.p, 'fedora', 'workload install', 'dnf', 'install', retry_dnf=True)
                self.assertIs(result, success)
                self.assertEqual(self.p.m.call_count, 2)
        self.assertIn('Cannot prepare internal mirrorlist: Curl error (28)', self.log.getvalue())

    def test_dnf5_download_failed_summary_retries_metalink_and_mirrorlist_timeouts(self):
        url = b'https://mirror.invalid/updates'
        timeout = b'Download failed: Curl error (28): Timeout was reached for ' + url
        for source, mirror_error in ((b'metalink', b'Parse error'), (b'mirrorlist', b'No URLs in mirrorlist')):
            with self.subTest(source=source):
                summary = b'Failed to download metadata (' + source + b': "' + url + b'") for repository "updates": ' + timeout
                progress = b'>>> ' + timeout + b',Cannot prepare internal mirrorlist: ' + mirror_error
                failure = read(b'', 1, progress + b'\n' + summary)
                success = read(b'')
                self.p.m.reset_mock()
                self.p.m.side_effect = [failure, success]
                result = probe.package_command(self.p, 'fedora', 'workload install', 'dnf', 'install', retry_dnf=True)
                self.assertIs(result, success)
                self.assertEqual(self.p.m.call_count, 2)
        self.assertIn('Download failed: Curl error (28)', self.log.getvalue())

    def test_not_a_confirmed_download_timeout_means_no_retry(self):
        for result in (read(b'DNF warning', 0, DNF_TIMEOUT),
                       read(DNF_TIMEOUT, 1, b'Failed to resolve the transaction'),
                       read(DNF_TIMEOUT + b'Status code: 404\n', 1, DNF_FAILED),
                       read(DNF_TIMEOUT + b'Repositories loaded.\n', 1, DNF_FAILED),
                       read(b'', 1, b'Failed to download metadata for repository "updates": No URLs in mirrorlist'),
                       read(b'', 1, DNF_FAILED)):
            with self.subTest(stderr=result.err):
                self.p.m.reset_mock()
                self.p.m.return_value = result
                self.assertIs(probe.package_command(self.p, 'fedora', 'workload install', 'dnf', 'install', retry_dnf=True), result)
                self.p.m.assert_called_once()
        self.assertNotIn('retrying', self.log.getvalue())

    def test_other_managers_log_own_errors_from_both_streams(self):
        failed = read(b'\x1b[31mNo provider of jq found.\x1b[0m', 104,
                      b'\x1b]0;hidden\x07Repository error at /home/agent/private.conf\n::warning:: spoof ##[error]')
        self.p.m.return_value = failed
        self.assertIs(probe.package_command(self.p, 'opensuse', 'workload install', 'zypper', 'install'), failed)
        self.p.m.assert_called_once()
        log = self.log.getvalue()
        self.assertEqual(log.count('\n'), 1)
        self.assertIn('Repository error at [redacted]', log)
        self.assertIn('No provider of jq found.', log)
        for unsafe in ('\x1b', 'hidden', '/home/agent', '::', '##['):
            self.assertNotIn(unsafe, log)
        self.assertLessEqual(len(probe.package_log_text('x' * 2000)), 800)


class MachineIdTally(unittest.TestCase):
    def test_distinct_ids_pass(self):
        result = probe.machine_id_tally('uninitialized', {'a': read(b'1'*32 + b'\n'), 'b': read(b'2'*32 + b'\n')})
        self.assertEqual(result, {'pass': True, 'image': 'uninitialized', 'machines': 2, 'failed_reads': {}, 'shared': []})

    def test_an_image_id_fails(self):
        self.assertFalse(probe.machine_id_tally('3'*32, {'a': read(b'1'*32)})['pass'])
        self.assertTrue(probe.machine_id_tally('', {'a': read(b'1'*32)})['pass'])

    def test_a_failed_read_names_the_machine_without_ids(self):
        result = probe.machine_id_tally('uninitialized', {'a': read(b'1'*32), 'b': read(b'', 255, b'nsl: the VM is stopping'),
                                                          'c': read(b'2'*32, 1)})
        self.assertFalse(result['pass'])
        self.assertEqual(result['failed_reads'], {
            'b': {'returncode': 255, 'length': 0, 'output': '', 'stderr': 'nsl: the VM is stopping', 'seconds': 0.25},
            'c': {'returncode': 1, 'length': 32, 'output': '', 'stderr': '', 'seconds': 0.25}})
        self.assertEqual(result['shared'], [])
        self.assertEqual(probe.machine_id_tally('', {'a': read(b'uninitialized')})['failed_reads']['a']['output'], 'uninitialized')

    def test_a_shared_id_names_the_machines(self):
        result = probe.machine_id_tally('', {'a': read(b'1'*32), 'b': read(b'2'*32), 'c': read(b'1'*32)})
        self.assertEqual((result['pass'], result['shared'], result['failed_reads']), (False, [['a', 'c']], {}))


CLOUD_INIT_KEYS = ['apt', 'ca_certs', 'package_update', 'package_upgrade', 'packages', 'runcmd', 'write_files']
CLOUD_INIT_CAPABILITY = {'interface': 1, 'cloud_init': '25.1.4', 'datasource': 'nocloud', 'keys': CLOUD_INIT_KEYS}


def cloud_init_state(**overrides):
    """What the state script prints for a machine that ships cloud-init switched off."""
    state = dict(version='25.1.4',
                 config=dict(datasource_list=['NoCloud'], network={'config': 'disabled'}, users=[], preserve_hostname=True,
                             manage_etc_hosts=False, **probe.compose.cloud_init_modules(CLOUD_INIT_KEYS)),
                 marker=True, status='status: disabled', active=[],
                 masked={name: dict({'enabled': 'masked'}, **({'active': 'inactive'} if '@' not in name else {}))
                         for name in probe.CLOUD_INIT_MASKED},
                 host_keys=[], ran=False, generator=False)
    state.update(overrides)
    return state


class CloudInitResult(unittest.TestCase):
    """The cloud_init check accepts an image only when cloud-init stays off and runs its keys' modules."""

    def test_a_good_state_passes(self):
        result = probe.cloud_init_result(CLOUD_INIT_CAPABILITY, cloud_init_state())
        self.assertTrue(result['pass'], result['checks'])
        self.assertEqual(result['version'], '25.1.4')
        self.assertEqual(result['checks']['config'], True)

    def test_each_deviation_fails(self):
        state = cloud_init_state()
        cases = {
            'wrong version': (CLOUD_INIT_CAPABILITY, dict(version='26.1')),
            'extra module': (CLOUD_INIT_CAPABILITY, dict(config=dict(state['config'], cloud_config_modules=['apt_configure', 'runcmd', 'bootcmd']))),
            'a default account': (CLOUD_INIT_CAPABILITY, dict(config=dict(state['config'], users=[{'name': 'debian'}]))),
            'no marker': (CLOUD_INIT_CAPABILITY, dict(marker=False)),
            'an active unit': (CLOUD_INIT_CAPABILITY, dict(active=['cloud-init-hotplugd.socket'])),
            'a name not masked': (CLOUD_INIT_CAPABILITY, dict(masked=dict(state['masked'], **{'sshd.service': {'enabled': 'enabled', 'active': 'active'}}))),
            # A masked unit must be inactive, not on its way in or out, and not failed.
            'a masked unit activating': (CLOUD_INIT_CAPABILITY, dict(masked=dict(state['masked'], **{'ssh.service': {'enabled': 'masked', 'active': 'activating'}}))),
            'a masked unit failed': (CLOUD_INIT_CAPABILITY, dict(masked=dict(state['masked'], **{'ssh.service': {'enabled': 'masked', 'active': 'failed'}}))),
            'a masked unit with no state': (CLOUD_INIT_CAPABILITY, dict(masked=dict(state['masked'], **{'ssh.service': {'enabled': 'masked', 'active': ''}}))),
            'a host key': (CLOUD_INIT_CAPABILITY, dict(host_keys=['/etc/ssh/ssh_host_ed25519_key'])),
            'cloud-init ran': (CLOUD_INIT_CAPABILITY, dict(ran=True)),
            'a generator link': (CLOUD_INIT_CAPABILITY, dict(generator=True)),
            'an unknown key': (dict(CLOUD_INIT_CAPABILITY, keys=CLOUD_INIT_KEYS + ['hostname']), {}),
            'another interface': (dict(CLOUD_INIT_CAPABILITY, interface=2), {}),
        }
        for name, (capability, overrides) in cases.items():
            with self.subTest(name):
                self.assertFalse(probe.cloud_init_result(capability, cloud_init_state(**overrides))['pass'])


FAKE_CLOUDINIT_CONFIG = '''def read_conf_with_confd(path):
    return {'datasource_list': ['NoCloud'], 'network': {'config': 'disabled'}, 'users': [],
            'preserve_hostname': True, 'manage_etc_hosts': False}
'''


def systemctl(list_units='', is_active='printf \'inactive\\n\''):
    """A fake systemctl body; systemctl exits nonzero for masked and inactive units."""
    return ('#!/bin/sh\n'
            'case $1 in\n'
            f'  list-units) {list_units} ;;\n'
            "  is-enabled) printf 'masked\\n' ;;\n"
            f'  is-active) {is_active} ;;\n'
            'esac\n')


class CloudInitStateScript(unittest.TestCase):
    """The state script reads cloud-init's own state, and records a failed read as an error."""

    def state(self, tmp, systemctl_body):
        """Run the script on the host with fakes first on PATH: systemctl, cloud-init, the cloudinit package."""
        binaries = Path(tmp)/'bin'
        binaries.mkdir()
        for name, body in (('systemctl', systemctl_body), ('cloud-init', '#!/bin/sh\nprintf \'status: disabled\\n\'\n')):
            (binaries/name).write_text(body)
            (binaries/name).chmod(0o755)
        package = Path(tmp)/'python/cloudinit'
        package.mkdir(parents=True)
        (package/'__init__.py').write_text('')
        (package/'version.py').write_text('def version_string():\n    return "25.1.4"\n')
        (package/'util.py').write_text(FAKE_CLOUDINIT_CONFIG)
        run = subprocess.run(['python3', '-c', probe.CLOUD_INIT_STATE], capture_output=True, text=True,
                             env=dict(os.environ, PATH=f'{binaries}:{os.environ["PATH"]}', PYTHONPATH=str(package.parent)))
        self.assertEqual(run.returncode, 0, run.stderr)
        return json.loads(run.stdout)

    def test_a_failed_unit_list_is_an_error_not_an_empty_list(self):
        with tempfile.TemporaryDirectory() as tmp:
            state = self.state(tmp, systemctl(list_units="printf 'cloud-init.target loaded active active x\\n'; exit 1"))
            self.assertIsInstance(state['active'], str)
            self.assertFalse(probe.cloud_init_result(CLOUD_INIT_CAPABILITY, state)['checks']['active'])

    def test_an_instance_of_a_masked_template_unit_is_listed(self):
        with tempfile.TemporaryDirectory() as tmp:
            state = self.state(tmp, systemctl(list_units='case "$*" in *sshd-keygen@*) '
                                              "printf 'sshd-keygen@rsa.service loaded activating start x\\n' ;; esac"))
            self.assertEqual(state['active'], ['sshd-keygen@rsa.service'])

    def test_a_masked_unit_that_is_activating_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            state = self.state(tmp, systemctl(is_active="case $2 in ssh.service) printf 'activating\\n' ;; "
                                                       "*) printf 'inactive\\n' ;; esac"))
            self.assertEqual(state['masked']['ssh.service'], {'enabled': 'masked', 'active': 'activating'})
            self.assertFalse(probe.cloud_init_result(CLOUD_INIT_CAPABILITY, state)['checks']['masked'])


if __name__ == '__main__':
    unittest.main()