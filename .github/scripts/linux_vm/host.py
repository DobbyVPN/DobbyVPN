"""One disposable KVM guest. No inbound ports, host credentials or writable shares."""
import ipaddress
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import time

HERE = Path(__file__).resolve().parent
LIMIT = 'DOBBYVPN_COMMAND_DEADLINE_MONOTONIC'


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


def stage(source, dest):
    run('git', 'init', '-q', dest)
    run('git', '-C', dest, 'fetch', '-q', '--depth=1', source.resolve().as_uri(), 'HEAD')
    run('git', '-C', dest, 'checkout', '-q', '--detach', 'FETCH_HEAD')
    head = subprocess.check_output(['git', '-C', source, 'rev-parse', 'HEAD']).decode().strip()
    if subprocess.check_output(['git', '-C', dest, 'rev-parse', 'HEAD']).decode().strip() != head:
        raise ValueError('checkout changed')
    return head


def collect(archive, target):
    # No symlink, ownership, permissions or path metadata from the guest.
    remaining = 512 * 1024 * 1024
    with tarfile.open(archive, 'r|gz') as stream:
        for i, member in enumerate(stream):
            path = Path(member.name)
            remaining -= member.size
            if (not member.isfile() or path.is_absolute() or '..' in path.parts
                    or i > 10000 or remaining < 0 or member.size < 0):
                raise ValueError('bad guest evidence')
            dest = target / path
            dest.parent.mkdir(parents=True, exist_ok=True)
            with stream.extractfile(member) as src, dest.open('xb') as out:
                shutil.copyfileobj(src, out)


def guest_network(routes):
    # Only suppress the synthetic router advertisement on an IPv4-only host.
    # An existing route always keeps the mandatory guest connectivity probe.
    if not isinstance(routes, list):
        raise ValueError('invalid host route inventory')
    for route in routes:
        destination = route['dst']
        if destination == 'default':
            return 'user,model=virtio-net-pci,ipv6=on'
        address = ipaddress.IPv6Network(destination, strict=False).network_address
        if not (address.is_link_local or address.is_loopback or address.is_multicast):
            return 'user,model=virtio-net-pci,ipv6=on'
    return 'user,model=virtio-net-pci,ipv6=off'


def boot(folder, temp, deadline):
    logs = temp/'torturer-cli/logs'
    logs.mkdir(parents=True, exist_ok=True)
    progress = logs/'functional.stdout.log'
    status = logs/'vm-status.log'
    ports = {'health':logs/'vm-health.log', 'phase':logs/'vm-phase.log', 'progress':progress, 'status':status, 'evidence':folder/'guest.tar.gz'}
    routes = json.loads(subprocess.check_output(['ip','-j','-6','route','show','table','all']))
    network = guest_network(routes)
    print('Host route inventory selected guest networking', network, flush=True)
    cmd = ['qemu-system-x86_64','-machine','q35,accel=kvm','-cpu','host',
           '-smp',str(min(4,os.cpu_count() or 2)),'-m','6144','-display','none','-no-reboot',
           '-monitor','none','-serial','none','-device','virtio-serial-pci',
           '-nic',network]
    for name in ('root','seed','input'):
        form = 'qcow2' if name == 'root' else 'raw,readonly=on'
        cmd.extend(['-drive',f'if=virtio,file={folder/name},format={form}'])
    for name, file in ports.items():
        cmd.extend(['-chardev',f'file,id={name},path={file}',
                    '-device',f'virtserialport,chardev={name},name={name}'])
    # The host watchdog includes only the original separate 180 s cleanup allowance.
    run(*cmd, cwd=folder, env={'PATH':'/usr/bin:/bin','HOME':str(folder)},
        timeout=max(1,deadline-time.monotonic()+180))
    if ports['evidence'].stat().st_size:
        collect(ports['evidence'], temp/'torturer-vm-evidence')
    if status.read_text().splitlines() != ['booted','provisioned','ready','passed']:
        raise RuntimeError('guest did not complete successfully')
    if ports['phase'].read_text().splitlines() != ['prepare', 'run', 'cleanup'] or not ports['health'].stat().st_size:
        raise RuntimeError('missing guest phase or heartbeat')
    if not progress.stat().st_size or not (temp/'torturer-vm-evidence/run.json').is_file():
        raise RuntimeError('missing guest evidence')


def main():
    temp = Path(os.environ['RUNNER_TEMP'])
    source = Path.cwd()
    deadline = float(os.environ[LIMIT])
    with tempfile.TemporaryDirectory(dir=temp,prefix='isolated-') as name:
        work = Path(name)
        data = work/'data'
        data.mkdir()
        product = work/'product'
        head = stage(source, product)
        tests = stage(source/'torturer', product/'torturer')
        print('Staged product', head, 'Torturer', tests, flush=True)
        run('git','-C',product/'torturer','update-ref','refs/remotes/origin/'+os.environ['GITHUB_REF_NAME'],tests)
        (data/'ref').write_text(os.environ['GITHUB_REF'])
        run('tar','-cf', data/'source.tar','-C', work,'product')
        goroot = subprocess.check_output(['go','env','GOROOT'],text=True).strip()
        run('tar','-cf',data/'go.tar','-C',goroot,'.')
        shutil.copyfile(temp/'torturer-profile.toml', data/'profile')
        shutil.copyfile(HERE/'guest.py', data/'guest.py')
        (data/'budget').write_text(str(time.time()+deadline-time.monotonic()))
        run('genisoimage','-quiet','-R','-V','DOBBYINPUT','-o',work/'input',data)
        run('cloud-localds',work/'seed',HERE/'user-data')
        run('qemu-img','create','-q','-f','qcow2','-F','qcow2','-b',temp/'noble.img', work/'root','24G')
        boot(work, temp, deadline)


if __name__ == '__main__':
    main()
