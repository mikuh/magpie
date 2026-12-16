"""Exercise the real activation and recovery functions without Docker or secrets."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


# Supply only the commands that contact the containers and the HTTPS listener.
# Use an isolated working directory, including for the atomic symlink switch.
FIXTURE = r"""
set -Eeuo pipefail
root=$PWD
revision=trial
release=$root/new
previous=$root/old
domain=example.test
mkdir old new
touch old/compose.yaml
echo 'MAGPIE_ADMIN_PASSWORD_FILE: /run/secrets/admin-password' > new/compose.yaml
if [[ $scenario == fresh ]]; then previous=; else ln -s "$previous" "$root/current"; fi

compose() {
  echo "${1##*/} ${2} ${!#}" >> "$root/actions"
  if [[ $2 = exec ]]; then printf '%032d\n' 0; return; fi
  if [[ $2 == up && ${!#} == app ]]; then
    echo "${1##*/}" > "$root/which"
    if [[ $scenario == signal && $1 == "$release" ]]; then kill -TERM $$; fi
  fi
}

curl() {
  case "${!#}" in
  http://127.0.0.1:3430/api/billing)
    cat >/dev/null
    if [[ $scenario == app && $(cat which) == new ]]; then return 22; fi
    echo '{"backend":"postgres"}' ;;
  */organization/) echo 200 ;;
  https://example.test/admin/)
    if [[ $scenario == admin || $(cat which) == old ]]; then echo 404; else echo 200; fi ;;
  */api/overview|*/v1/models) echo 401 ;;
  *)
    if [[ $scenario == broken || ( $scenario != ok && $scenario != promote && $scenario != admin && $(cat which) == new ) ]]; then
      echo 200
    else
      echo 404
    fi ;;
  esac
}

mv() {
  if [[ $scenario == promote ]]; then return 1; fi
  python3 -c 'import os; os.replace(".next", "current")'
}
"""


class Switch(unittest.TestCase):
    def test_recovery(self):
        script = Path(__file__).with_name("install.sh").read_text()
        activation = script[script.index("activate() {"):]
        for scenario in ("ok", "fresh", "app", "https", "admin", "promote", "signal", "broken"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as directory:
                run = subprocess.run(
                    ["bash", "-c", FIXTURE + activation],
                    cwd=directory, env={"PATH": os.environ["PATH"], "scenario": scenario},
                    text=True, capture_output=True, timeout=8,
                )
                actions = Path(directory, "actions").read_text().splitlines()
                self.assertEqual(run.returncode == 0, scenario == "ok", run.stderr)
                pointer = Path(directory, "current")
                if scenario == "fresh":
                    self.assertFalse(pointer.is_symlink())
                else:
                    self.assertEqual(pointer.resolve().name, "new" if scenario == "ok" else "old")
                self.assertEqual(actions[0], "new stop edge")
                self.assertEqual(actions[-1], {
                    "ok": "new up edge", "fresh": "new stop edge", "broken": "old stop edge",
                }.get(scenario, "old up edge"), run.stderr)
                if scenario == "app":
                    self.assertNotIn("new up edge", actions)


if __name__ == "__main__":
    unittest.main()
