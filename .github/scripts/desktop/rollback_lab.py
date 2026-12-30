import os, json, secrets
from pathlib import Path
import windows_system_install_check as m

def main():
    if os.environ.get("GITHUB_REF") != "refs/heads/diag/527-msi-nrpt-pair" or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted":
        raise RuntimeError("disposable runner only")
    tmp = Path(os.environ["RUNNER_TEMP"])
    sid = m._powershell(m.SID).strip().splitlines()[-1].strip()
    if not m.re.fullmatch(r"S-1-5-21-(?:\d+-){3}\d+", sid):
        raise RuntimeError("missing runner SID")
    props = ("DOBBYVPN_CONTROL_PIPE_SID="+sid,)
    def owner():
        return m._powershell(r"""
$envs = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Services\DobbyVPN Go backend' -ErrorAction Stop).Environment
$expected = 'DOBBYVPN_CONTROL_PIPE_SID=' + [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
$ids = @($envs | Where-Object {$_ -like 'DOBBYVPN_CONTROL_PIPE_SID=*'})
Write-Output ($ids.Count -eq 1 -and $ids[0] -eq $expected)
""").strip() == "True"
    journal = Path(os.environ["SystemRoot"])/"System32/config/systemprofile/AppData/Local/DobbyVPN-NRPT-v1.json"
    assert not journal.exists()
    result = {}
    for case, package in (("fixed",Path(os.environ["PACKAGE"])), ("legacy",tmp/"legacy.msi")):
        assert m.product_state() == ("absent",False)
        assert m.msiexec_as_system(package,tmp/(case+"-install.log"),properties=props) == 0
        try:
            assert owner() and m.product_state() == ("Running", True)
            log = tmp/(case+"-failure.log")
            code = m.msiexec_as_system(tmp/"fault.msi",log,properties=props+("WIXFAILWHENDEFERRED=1",))
            text = m.read_log(log)
            proof = [s for s in text.splitlines() if "FailWhenDeferred" in s and ("returned actual error" in s or "Return value 3" in s)]
            for marker in ("ActionStart(Name=DeleteServices", "ActionStart(Name=RemoveRegistryValues", "ServiceInstall(Name=DobbyVPN Go backend", "RegAddValue(Name=Environment", "FailWhenDeferred returned", "RegRemoveValue(Name=Environment"):
                print(case, marker, [i for i,line in enumerate(text.splitlines()) if marker in line],flush=True)
            print(case, "rc",code,"fault markers",len(proof),"state",m.product_state(),"owner restored",owner(),flush=True)
            assert code == 1603 and proof and text.count("ServiceInstall(Name=DobbyVPN Go backend") >= 2
            result[case] = owner() and m.product_state() == ("Running",True)
            if case == "fixed" and result[case]:
                # Simulate interruption after journaling, before adding a rule.
                # Never alter DNS policy on the networked CI host.
                with journal.open("x", encoding="utf-8") as handle:
                    json.dump(dict(version=1,owner=secrets.token_hex(16),servers=["192.0.2.53"],id=""),handle)
                assert journal.is_file()
        finally:
            if not owner():
                # Repair the disposable installation before exercising normal uninstall.
                print(case,"repair",m.msiexec_as_system(package,tmp/(case+"-repair.log"),properties=props+("REINSTALL=ALL","REINSTALLMODE=amus")),flush=True)
            rc = m.msiexec_as_system(package,tmp/(case+"-cleanup.log"),action="/x")
            print(case,"cleanup",rc,m.product_state(),"journal absent",not journal.exists(),flush=True)
            assert rc == 0 and not journal.exists() and m.product_state() == ("absent",False)
    print(result)
    assert result["fixed"] and m.product_state()==("absent",False)
if __name__=="__main__":
    main()
