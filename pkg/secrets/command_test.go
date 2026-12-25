package secrets

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// turnBack undoes the visible form.
func turnBack(t *testing.T, text string) string {
	t.Helper()
	return regexp.MustCompile(`⟦U\+([0-9A-F]+)⟧`).ReplaceAllStringFunc(text, func(match string) string {
		code, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(match, "⟦U+"), "⟧"), 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		return string(rune(code))
	})
}

// The receipt shows a command exactly as it runs, or the command does not start.
// What stands here starts, and its receipt turns back into the same bytes.
func TestReceiptCommandIsTheCommandThatRuns(t *testing.T) {
	for _, command := range []string{
		"systemctl restart nginx.service && systemctl is-active nginx.service", "dpkg --configure -a", "journalctl -u ssh --since '10 min ago' | tail -n 50",
		"rm -rf 'a b' / 'c'", "rm -rf -- /etc", "curl http://127.0.0.1:8080/health; ping6 fe80::1; date -d 10:30:00", "docker run -u 1000:1000 -p 8080:80 app",
		"cp -p /etc/fstab /etc/fstab.bak", "mkdir -p /srv/a:b", "git clone ssh://git@example.org:22/x.git", "sudo -u root systemctl status cron",
		// Search and replace expressions, formats, an ordinary cookie and a program that asks are no credentials.
		"sed -n '/password:/p' f", "grep -rn 'token=.*' /etc/app", "sed -i 's/password=.*/password=***/' f", "printf 'token: %s\\n' abc", "curl -H 'Cookie: a=b; c=d' http://127.0.0.1/",
		"GIT_ASKPASS=reboot git fetch", "grep -r password= /etc", "sudo grep -n 'password: ' /etc/x.conf", "find / -name '*.pwd' -newer x", "awk -v token=x '{print}' f", "PWD=/srv ls", "OLDPWD=x cd -",
		"tool --password --dangerous-flag", "tool --no-password db", "tool --password-file /etc/pw", "PASSWORD_FILE=/run/pw ./run", "npm_config_cache=/tmp/npm npm ci",
		"mysql -p app", "mysql -uroot -P 3306 -e 'select 1; select 2' app", "ssh-keygen -t ed25519 -f k -N ''", "sshpass -e ssh -p 2222 host", "sshpass -f /root/pw ssh -p 2222 host", "htpasswd -c -B /etc/users app",
		"openssl rsa -passin file:/root/pw -in k.pem", "openssl enc -pass stdin -in x", "curl --user-agent a:b http://127.0.0.1/", "curl -u app http://127.0.0.1/", "curl -d '{\"user\":\"app\",\"password\":\"\"}' http://127.0.0.1/",
		"printf '%s\\n' reboot | sh # chpasswd", "echo 'state:done' > f", "cat users | chpasswd", "chpasswd < /root/users",
		// The credential is read, or made, on the server.
		"mysql -p\"$DB_PASSWORD\" app", "mysql -p$(cat /root/pw) app", "tool --password \"$(cat /root/pw)\"", "tool --token=${TOKEN}", "tool --token `cat t`", "DB_PASSWORD=\"$(openssl rand -hex 16)\" ./migrate",
		"sshpass -p \"$PW\" ssh host", "redis-cli -a $PW ping", "ssh-keygen -f k -N \"$PW\"", "openssl rsa -passin pass:$PW -in k", "openssl rsa -passin env:PW -in k", "curl -u \"app:$PW\" http://127.0.0.1/",
		"curl -H \"Authorization: Bearer $TOKEN\" http://127.0.0.1/", "curl -H @/root/header http://127.0.0.1/", "psql \"postgres://app:$PW@db/app\"", "htpasswd -nb app \"$PW\"", "echo \"app:$PW\" | sudo chpasswd", "printf 'app:%s\\n' \"$PW\" | chpasswd",
		"chpasswd <<EOF\napp:$PW\nEOF", "sh -c 'DB_PASSWORD=\"$PW\" ./migrate; mysql -p\"$PW\"'",
		// Diagnosis and repair as an agent writes it.
		"systemctl status chpasswd && echo done:ok", "echo 'status:done'; grep chpasswd /etc/passwd", "printf 'ratio: %s\\n' 1; dpkg -l chpasswd", "sshpass -f /root/pw ssh h",
		"openssl rsa -passin file:/root/pw -in k", "mysql -p\"$(cat /root/pw)\" app", "openssl enc -pass file:/root/pw -in x", "openssl enc -pass stdin -in x",
		"df -h; free -m; uptime", "for i in 1 2 3; do echo $i; sleep 1; done", "docker ps --format '{{.Names}}\t{{.Status}}' | sort", "docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' app",
		"ps aux --sort=-%mem | head -n 20", "ss -tlnp | awk '{print $4}'", "awk -F: '{print $1\":\"$3}' /etc/passwd", "find /var/log -name '*.gz' -mtime +30 -delete", "find / -xdev -type f -size +100M -exec ls -lh {} \\; 2>/dev/null",
		"journalctl -u nginx --since today -g 'token=.*'", "journalctl --grep='password=.*' -n 5", "git grep -n 'password=x'", "curl -fsS -o /dev/null -w '%{http_code}\\n' http://127.0.0.1:8080/", "curl -sH 'Accept: application/json' http://127.0.0.1/",
		"if [ -z \"$DB_PASSWORD\" ]; then echo missing; fi", "[ \"$TOKEN\" = \"$OTHER\" ] && echo same", "test -f /root/pw && echo ok", "while IFS=: read -r u p rest; do echo \"$u\"; done < /etc/passwd",
		"cat > /etc/x.conf <<'E'\nlisten: 80\npassword: ${PW}\ntoken: $T\nE", "cat > run.sh <<'E'\n#!/bin/sh\nDB_PASSWORD=\"$PW\" ./x\nmysql -p\"$PW\" app\nE", "sh -c 'DB_PASSWORD=\"$PW\" ./migrate'", "bash -lc 'cd /srv && ls'",
		"echo \"it's done; ok\"", "git commit -m \"don't (x\"", "python3 -c 'import os; print(os.environ.get(\"DB_PASSWORD\"))'", "python3 - <<'E'\npassword = os.environ[\"PW\"]\npw = getpass()\nE", "PW=$(cat /root/pw); mysql -p\"$PW\" app",
		"sed 's/password=.*/password=REDACTED/' f", "sed 's/\\(password=\\).*/\\1***/' f", "sed -n '/password=x/p' f", "sed -i 's/^PasswordAuthentication yes/PasswordAuthentication no/' /etc/ssh/sshd_config", "sed -E 's/(token=)[^&]+/\\1***/g' f", "sed -i \"s|^DB_PASSWORD=.*|DB_PASSWORD=$PW|\" .env",
		"jq '.token' f", "jq -r '.[] | \"token=\\(.token)\"' f", "jq 'select(.password==\"abc\")' f", "jq --arg pw \"$PW\" '.password=$pw' f", "kubectl get secret app -o jsonpath='{.data.password}' | base64 -d | wc -c", "kubectl --client-key=/etc/k/x.key get pods",
		"wget --private-key=/root/k.pem https://x/", "mount -o username=app,password=$PW,uid=1000 //h/s /mnt", "tool --token ${TOKEN:-}", "tool --password \"${PW:-$(cat f)}\"", "GOOGLE_APPLICATION_CREDENTIALS=/root/sa.json ./x", "PASSWORD= ./x", "PASSWORD='' ./x", "read -rs DB_PASSWORD < f",
		"cp -a /etc/nginx{,.bak}", "mkdir -p /srv/{a,b}/c", "for i in {1..5000}; do :; done", "rm -rf /tmp/*", "/usr/lib/postgresql/*/bin/pg_ctl status", "echo $((1<2 ? 3 : 4))", "(( x > 3 )) && echo y", "[[ $x =~ ^a(b|c)$ ]] && echo m",
		"case $1 in start|stop) echo a;; *) echo b;; esac", "f() { local x=1; echo $x; }; f", "arr=(a b c); echo ${arr[@]} ${#arr[@]}", "cat <<-E | tee x\n\ta\n\tE", "tar czf - /etc | wc -c", "systemctl show -p Environment app", "command -v chpasswd && echo done:ok", "ls -l /usr/sbin/chpasswd && echo done:ok",
		"chpasswd < /root/users && systemctl restart x", "gh auth login --with-token < /root/t", "ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub", "ssh-keygen -y -f k", "ssh-keygen -A", "openssl x509 -in c.pem -noout -dates", "openssl s_client -connect a:443 -servername a </dev/null", "openssl rand -hex 24 > /root/pw", "openssl passwd -6 -in /root/pw", "redis-cli -h 127.0.0.1 info", "redis-cli -n 1 keys 'a*'",
		"mysqldump --single-transaction -uroot app > /tmp/x.sql", "mysql -N -e 'show processlist'", "mysqladmin -i1 -c3 status", "curl -Lso /tmp/x https://a.b/c", "curl --cert /root/c.pem --key /root/k.pem https://a/", "curl -XPOST -d 'a=b&c=d' http://127.0.0.1/", "rsync -a a:/x/ /y/", "date '+%Y-%m-%d %H:%M'",
		"apt-get -y -o Dpkg::Options::='--force-confold' install -f", "dpkg -l | awk '/^iF/{print $2}'", "logrotate -f /etc/logrotate.conf", "du -xsh /var/* | sort -h", "timeout 10 grep -r 'password=abc' /etc", "sudo -u app grep 'token=abc' f", "env LC_ALL=C grep 'token=abc' f", "xargs -0 grep -l 'token=abc' < f",
		"echo 'a' | tr a-z A-Z", "trap 'rm -f \"$t\"' EXIT; t=$(mktemp)", "eval \"$(ssh-agent -s)\"", "psql -c \"select * from t where token = '$T'\"", "echo \"DB_PASSWORD=$(openssl rand -hex 24)\" >> .env", "printf 'DB_PASSWORD=%s\\n' \"$PW\" >> .env", "printf '{\"password\":\"%s\"}' \"$PW\" | curl -d @- http://127.0.0.1/",
		"echo ${x#*password=}", "echo ${x//password=*/}", "docker compose -p app ps", "docker exec -i db mysql -uroot -p\"$PW\" app < x.sql", "nginx -t 2>&1 | tail -5", "echo a\\ b", "set -euo pipefail\ncd /srv\nls -la", "ip -4 addr show | grep -oP '(?<=inet )[0-9.]+'", "head -c 24 /dev/urandom | base64", "certbot certificates", "crontab -l | grep -v '^#'",
		"mysql -p\"$PW\"\r\nls\r\n", "ls # don't worry (really)", "echo \"DB_PASSWORD=$PW\nOTHER=1\" > .env", "mount -o password=$PW,uid=0 /x", "printf 'DB_PASSWORD=%s\\nOTHER=1\\n' \"$PW\" > .env", "netstat -an | awk '$6 == \"LISTEN\" {print $4 | \"sort\"}'",
		"kill -9 $(pgrep -f 'app --token')", "ufw status verbose; iptables -L -n", "echo 1 > /proc/sys/vm/drop_caches", "lsof -i :8080 -P", "tail -f /var/log/x | grep --line-buffered pass", "diff <(ls a) <(ls b)", "coproc cat", "select x in a b; do break; done",
		"getent passwd app", "passwd -S app", "systemd-run --pipe true", "echo '{\"a\": 1}' | python3 -m json.tool", "zcat /var/log/x.gz | grep -c 'password: '", "perl -ne 'print if /x/' f", "vi -c ':q' /etc/passwd", "openssl enc -aes-256-cbc -kfile /root/pw -in a", "curl -b 'a=b' -c /tmp/j http://127.0.0.1/", "docker login -u app --password-stdin < /root/pw", "nsswitch=1; cat <<E > x\npasswd: files systemd\nE",
		// Every character comes back.
		"rm -rf /x\rls", "rm -rf /x\x1b[2K\x1b[1Gls", "a\nb\tc", "a\u009bb\u0085c\x7f", "a\u202eb\u2066c\u200bd", "a\u2028b\u00a0c\ufeffd", "echo ⟦U+000D⟧ ⟧", "echo 'grüße 你好' \\n",
		"cp 'שלום עולם' تقرير.pdf", "cat cafe\u0301 e\u0302\u0301", "ls हिन्दी ผู้ใช้", "a\u0301\u0302\u0303\u20ddb", "\ufffd", "echo [REDACTED]", "echo \"unfinished", "coproc cat", "coproc X { ls; }", "docker run -d \\\n  --name app \\\n  -e DB_PASSWORD=\"$PW\" \\\n  app", "cat > f <<'E'\nfoo \\\n  bar\nE", "sed -i '/a/a\\\nb' f", "case x in x) id;; esac", "", "echo a\u2800b", "echo \U0001D159\U00016FE4x",
	} {
		text, err := ReceiptCommand(command)
		if err != nil {
			t.Errorf("%q was refused", command)
		} else if back := turnBack(t, text); back != command {
			t.Errorf("%q is shown as %q, which is %q", command, text, back)
		}
	}
}

// A credential written out in the command is refused, however the shell joins
// the word. Nothing is replaced, so nothing can hide where it stands.
func TestReceiptCommandRefusesAWrittenCredential(t *testing.T) {
	begin := func(kind string) string { return "-----BEGIN " + kind + "PRIVATE " + "KEY-----" }
	for _, command := range []string{ // #nosec G101 -- made-up credentials that have to be refused.
		"sshpass -psecret reboot", "sshpass -p secret reboot", "sshpass -v -P prompt -p secret true", "mysql -psecret app", "docker exec db -- mysql -uroot -p'my secret' app", "mysqldump -ps$'\\x65'cret app",
		"printf 'app:%s\\n' secret | chpasswd", "printf '%s:%s\\n' app secret | sudo -u root chpasswd", "echo 'app:secret' | chpasswd", "echo app:secret | sudo sh -c 'chpasswd'", "chpasswd <<< app:secret", "chpasswd <<'E-O'\nops:$PW\napp:secret\nE-O",
		"sh -c \"echo 'app:secret' | chpasswd\"", "echo app:secret | chpass\\\nwd", "echo app:secret | chpass'wd'",
		"htpasswd -b /etc/users app secret", "htpasswd -b /etc/users app secret more", "htpasswd -nb app secret", "htpasswd -n -b app secret", "htpasswd -b -C 10 -B /etc/users app secret", "htpasswd /etc/users app secret -b",
		"openssl rsa -passin pass:x -in k", "openssl rsa -passin pass\\:x -in k", "openssl rsa -passin pass':':x -in k", "openssl enc -pass \"pass:my secret\" -in x",
		"tool --password abc", "tool --password='abc'", "tool --passw\\\nord=x", "tool --pass'word'=x", "tool --password \\\n  secret run", "tool --api-key abc && id", "tool --token \"a b\"", "curl --oauth2-bearer abc http://127.0.0.1/",
		"DB_PASSWORD=x ./migrate", "DB_PASS'WORD'=x ./migrate", "DB_PASSWORD=x;reboot", "export PGPASSWORD=abc", "docker run -e DB_PASSWORD=abc app", "docker run -e 'DB_PASSWORD=my secret' app", "kubectl create secret generic x --from-literal=password=abc", "X_PASSWORD=reboot; $X_PASSWORD",
		"cat > .env <<E\nPORT=80\nDB_PASSWORD=abc\nE", "redis-cli -h 127.0.0.1 -a secret ping", "redis-cli -asecret ping", "ssh-keygen -t ed25519 -f k -N secret", "ssh-keygen -p -Psecret -N '' -f k",
		"curl -u app:secret http://127.0.0.1/", "curl -su app:secret http://127.0.0.1/", "curl --user=app:secret http://127.0.0.1/", "curl -H 'Authorization: Basic YTpi' http://127.0.0.1/", "curl -H \"X-Api-Key: abc\" http://127.0.0.1/", "curl -HAuthorization:abc http://127.0.0.1/",
		"curl -H'X-Api-Key: abc' http://127.0.0.1/", "curl -sH 'X-Api-Key: abc' http://127.0.0.1/", "wget --header='Private-Token: abc' http://127.0.0.1/", "curl -d '{\"user\":\"app\",\"password\":\"abc\"}' http://127.0.0.1/", "psql postgres://app:secret@db/app", "git clone https://x:abc@example.org/x.git",
		"sh -c 'mysql -pX'; id 'y'", "rm -rf 'a --password b' / 'c'", "echo \"$(mysql -psecret)\"", "echo `mysql -psecret`", "sh -c \"sh -c 'mysql -psecret'\"", "bash <<E\nmysql -psecret\nE",
		"echo ghp_" + strings.Repeat("a", 36), "echo ghp_" + strings.Repeat("a", 20) + "''" + strings.Repeat("a", 16), "grep glpat-" + strings.Repeat("b", 20) + " f",
		"echo '" + begin("OPENSSH ") + "'; reboot", "cat > k <<E\n" + begin("ENCRYPTED ") + "\nabc\nE", "echo -----BEGIN PGP PRIVATE " + "KEY BLOCK-----; reboot", "echo '-----BEGIN PRI''VATE KEY-----'",
		// The same in every other place, spelling and expansion a shell knows.
		"docker run --name grep -e DB_PASSWORD=secret app", "env -u grep DB_PASSWORD=secret ./migrate", "sudo -u grep DB_PASSWORD=secret ./m", "sudo --user grep DB_PASSWORD=secret ./m",
		"sshpass -p/secret reboot", "mysql -p/secret app", "DB_PASSWORD=/secret ./migrate", "openssl rsa -passin pass:/secret -in k", "curl -u app:/secret http://127.0.0.1/", "tool --password /secret", "tool --password 'abc%s'", "tool --password @x", "tool --password stdin", "tool --password file:x", "tool --password '!!!'",
		"echo ${X:-$(mysql -psecret app)}", "echo ${X:-$(echo app:secret | chpasswd)}", "echo \"${X:-$(mysql -psecret app)}\"", "echo ${X:-`mysql -psecret app`}", "echo $(( $(mysql -psecret app) ))", "echo ${X:-${Y:-$(mysql -psecret app)}}", "echo ${X/a/$(mysql -psecret app)}", "echo ${X:$(mysql -psecret app)}", "echo ${A[$(mysql -psecret app)]}", "(( x = $(mysql -psecret app) ))", "[[ $(mysql -psecret app) ]]", "cat <<E\n${X:-$(mysql -psecret app)}\nE", "a=($(mysql -psecret))", "echo $[ $(mysql -psecret app) ]", "echo ${X:-'}'$(mysql -psecret app)}", "echo \"${X:-\"}\"$(mysql -psecret app)}\"",
		"sh <<E1\nsh <<E2\nsh <<E3\nsh <<E4\nsh <<E5\nsh <<E6\nsh <<E7\nsh <<E8\nsh <<E9\nmysql -psecret app\nE9\nE8\nE7\nE6\nE5\nE4\nE3\nE2\nE1",
		"curl -sH'X-Api-Key: abc' http://127.0.0.1/", "curl -sSfLH'X-Api-Key: abc' u", "curl -sH'Authorization:abc' u", "curl -dpassword=abc u", "curl -sdpass=abc u", "curl -suapp:secret u", "docker run -eDB_PASSWORD=abc app", "docker run -ePASS=abc app", "docker run -iteDB_PASS=abc app", "curl -E /c.pem:secret u", "curl --cert /c.pem:secret u", "curl --proxy-user a:b u", "curl -U a:b u", "curl --proxy-u a:b u", "curl --heade 'X-Api-Key: a' u", "curl --proxy-header 'X-Api-Key: a' u",
		"mysql -Bpsecret app", "mysql -sNpsecret", "mysql --passw=secret", "mysql --pass=secret", "mariadb-dump -psecret a", "mysqldump -epsecret a", "mysql {-psecret,app}", "{mysql,-psecret,app}", "tool --pass{word,}=x", "mysql -p{secret,x}", "mysql {x..y,-psecret}", "tool --password{=x,}", "mysql {$X,-psecret}", "mysql {'a b',-p\"secret\"}",
		"mysql${IFS}-psecret", "sh -c 'mysql${IFS}-psecret'", "mysql$IFS-psecret", "P=secret; mysql -p$P app", "P=secret; mysql -p\"${P}\" app", "P=-psecret; mysql $P app", "A='--password secret'; tool $A", "m=mysql; $m -psecret", "mysql -p${X:-secret}", "DB_PASSWORD=${X:-hunter} ./x", ": ${P:=secret}; mysql -p$P", "for p in secret; do mysql -p$p; done", "A=(-psecret app); mysql \"${A[@]}\"", "mysql -p$P; P=secret", "f(){ mysql -p$P;}; P=secret; f",
		"mysql -psecret$X app", "curl -u app:x$PW u", "DB_PASSWORD+=secret", "export DB_PASSWORD+=secret", "declare -x DB_PASSWORD=x", "export 'DB_PASSWORD=x'", "readonly DB_PASSWORD='x y'", "DB_PASSWORD=(x)", "DB_PASSWORD[0]=x", "pwd=secret ./x", "NO_PASSWORD=x ./x",
		"/usr/bin/mysq? -psecret", "/usr/bin/m[y]sql -psecret", "sudo /usr/bin/mysq* -psecret", "echo app:secret | /usr/sbin/chpass??", "echo app:secret | $(which chpasswd)", "echo app:secret | sudo \"$(command -v chpasswd)\"", "X=chpasswd; echo app:secret | $X", "echo 'app: secret' | chpasswd", "printf 'app\\072secret\\n' | chpasswd", "echo -e 'app\\x3asecret' | chpasswd", "cat <<E | chpasswd\napp:secret\nE", "echo app:secret > f; chpasswd < f", "chpasswd < <(echo app:secret)", "echo app:secret | nsenter -t 1 chpasswd", "{ chpasswd; } <<< app:secret", "echo app:secret | tee x | docker exec -i c chpasswd", "echo app:secret | env -i chpasswd",
		"find / -exec mysql -psecret \\;", "find / -exec sh -c 'mysql -psecret' \\;", "awk 'BEGIN{system(\"mysql -psecret app\")}'", "awk 'BEGIN{system(\"mysql -p\" \"secret app\")}'", "awk '/\"/{system(\"mysql -psecret app\")}' f", "sed '1e mysql -psecret app' f", "sed 's/x/mysql -psecret app/e' f", "sed -i 's/^DB_PASSWORD=.*/DB_PASSWORD=hunter2/' .env", "sed -i 's/^\\(DB_PASSWORD=\\).*/\\1hunter2/' .env", "sed -i '$a DB_PASSWORD=abc' .env", "sed -i -e 's|^token=.*|token=abc|' f", "sed '/x/a\\\nDB_PASSWORD=abc' f", "sed 's/^DB_PASSWORD=.*/&hunter2/' f",
		"jq --arg password abc '.x=$password' f", "jq '.password = \"abc\"' f", "jq -n '{\"password\":\"abc\"}'", "jq -n '{password:\"abc\"}'", "rg --pre 'mysql -psecret' x f", "grep() { \"$@\"; }; grep mysql -psecret", "grep() { \"$@\"; }; grep env DB_PASSWORD=x ./m",
		"eval 'mysql -p'''secret", "eval 'my''sql' -psecret", "eval 'echo app:secret |' chpasswd", "eval mysql '-p\"secret\"'", "ssh h echo app:secret \\| chpasswd", "su -c'mysql -psecret app'", "su --command='mysql -psecret app'", "alias m='mysql -psecret'", "X=\"mysql -psecret app\"; $X", "trap 'mysql -psecret' EXIT", "bash -o pipefail -c 'mysql -psecret'", "sh -c 'env \"DB_PASSWORD=x\" y'", "watch 'mysql -psecret'", "bash -c \"mysql -p'secret'\"",
		"docker run -e 'DB_PASSWORD=$ecret' app", "sshpass -p'$ecret' reboot", "env 'DB_PASSWORD=$ecret;x' y", "mount -t cifs //h/s /mnt -o username=app,password=abc", "helm x --set a=b,auth.password=abc", "curl 'http://127.0.0.1/?token=abc'", "curl 'http://127.0.0.1/?a=b&token=abc'", "cat > f <<E\npassword = abc\nE", "cat > f <<E\n  password: abc\nE", "cat > f <<'E'\nenvironment:\n  - DB_PASSWORD=abc\nE",
		"printf 'DB_PASSWORD=%s\\n' secret >> .env", "printf '%s=%s\\n' DB_PASSWORD secret", "printf 'mysql -p%s app' secret | sh", "printf -v DB_PASSWORD %s secret", "printf -v P %s secret; mysql -p$P", "printf '{\"password\":\"%s\"}' abc", "echo 'DB_PASSWORD='secret", "mysql -p$(echo secret)", "mysql -p\"$(printf %s secret)\"",
		"curl -d '{\"password\":12345}' u", "curl -d '{\"password\": \"a b\"}' u", "curl -d \"{\\\"password\\\":\\\"abc\\\"}\" u", "python3 -c \"connect({'password': 'abc'})\"", "echo '{\\\"password\\\":\\\"abc\\\"}'",
		"$'my\\x73ql' -psecret", "mysql $'\\x2dpsecret'", "mysql $'\\055psecret'", "tool --password$'\\0751abc'", "tool $'--pass\\u0077ord' x", "mysql \\\n-psecret", "my\\\nsql -psecret", "mysql \"-p\"\"sec\"'ret'", "\\mysql -psecret", "/usr/bin/mysql -psecret", "tool --password -S3cret", "ssh-keygen -N -secret -f k", "sshpass -p -secret x", "openssl enc -k secret -in x", "openssl passwd -6 secret", "openssl rsa --passin pass:x", "redis-cli --pass abc", "redis-cli -a -abc",
		"ls & mysql -psecret &", "! mysql -psecret", "time mysql -psecret", "if mysql -psecret; then :; fi", "while mysql -psecret; do :; done", "x=1 mysql -psecret", ">f mysql -psecret", "mysql >f -psecret", "mysql 2>&1 -psecret", "coproc mysql -psecret", "function f { mysql -psecret; }", "case x in x) mysql -psecret;; esac", "( mysql -psecret )", "{ mysql -psecret; }", "a && b || mysql -psecret", "a |& mysql -psecret", "mysql -psecret\necho \"unfinished", "echo )\nmysql -psecret", "mysql -psecret app; echo )", "echo ok # DB_PASSWORD=abc", "DB_PASSWORD=\rsecret x", "DB_PASSWORD=\uE000 x", "mysql -p\uE000 x", "mysql -p$'\\uE000secret'", "mysql -p\uE001x",
		"curl app:secret@127.0.0.1/x", "psql postgres://app:/secret@db/app", "psql postgres://app:a%sb@db/app", "git -c http.extraHeader='Authorization: Basic abc' fetch", "curl -H 'Authorization: abc' u", "http u 'X-Api-Key:abc'", "TLS_PRIVATE_KEY=/secretbase64 x", "tool --private-key /secretbase64", "shopt -s extglob\necho @($(mysql -psecret))",
		"xargs mysql -psecret", "cat <<E; ls\n$(mysql -psecret)\nE\n", "chpasswd <<E; ls\napp:secret\nE\n", "cat > .env <<E && ls\nDB_PASSWORD=abc\nE\n", "printf $X 'app:%s\\n' secret | chpasswd", "tool --pass${X}word=x", "DB_PASS${X}WORD=x y", "env DB_PASS${X}WORD=x y", "curl -H \"X-Api-Key$X: abc\" u", "openssl enc -pass \"pass$X:abc\"", "echo app$X:secret | chpasswd", "tool --password$X=abc", "nohup mysql -psecret &", "A=mysql B=-psecret; $A $B", "IFS=:; X=mysql:-psecret; $X", "echo ${X:=mysql -psecret}", "exec mysql -psecret", "command mysql -psecret", "echo \"`mysql -psecret`\"", "echo `echo \\`mysql -psecret\\``", "cat <<E\n`mysql -psecret`\nE", "htpasswd -bc /f app /secret", "htpasswd -bnBC 10 app secret", "wget --http-password=/x u", "tool --password=-secret", "tool -password=abc", "tool -token abc", "dbPass=abc ./x", "userPassword=abc ./x",
		"docker run --name=grep -e DB_PASSWORD=x a", "timeout 5 docker run --name sed -e DB_PASSWORD=x a", "docker exec grep mysql -psecret", "ssh grep mysql -psecret", "xargs -I grep mysql -psecret", "grep x f | DB_PASSWORD=x ./m",
		"sshpass -p- ssh h", "mysql -p%s app", "curl -u app:%s u", "DB_PASSWORD=~/x ./m", "DB_PASSWORD='%d' ./m", "DB_PASSWORD=1 ./m", "tool --password env:X", "openssl rsa -passin pass:stdin -in k", "curl -fsSLHAuthorization:abc u", "curl --json '{\"token\":\"a\"}' u",
		"echo ${!X:-$(mysql -psecret)}", "echo ${X:0:$(mysql -psecret)}", "echo ${X%%$(mysql -psecret)}", "echo \"$(( ${X:-`mysql -psecret`} ))\"", "echo \"${X:-\"${Y:-$(mysql -psecret)}\"}\"", "bash <(echo mysql -psecret)", "env -S 'mysql -psecret'", "echo '* * * * * root mysql -psecret app' | crontab -",
		// What cannot be read to its end: too deep, multiplied too often, or no shell the reader knows.
		strings.Repeat("echo $(", 30) + "mysql -psecret" + strings.Repeat(")", 30), strings.Repeat("sh <<E\n", 9) + "id" + strings.Repeat("\nE", 9), "P=aaaaaaaaaaaaaaaa; " + strings.Repeat("P=$P$P; ", 20) + "echo $P", "echo " + strings.Repeat("{a,b}", 20), "eval \"$X )\"", "echo ok; fi\nid",
		"coproc mysql -psecret | cat", "coproc X { mysql -psecret; }",
		// A line continued inside a sign.
		"mysql$\\\n{IFS}-psecret", "mysql $\\\n'\\x2dpsecret'", "echo $\\\n(mysql -psecret)", "echo $\\\n\\\n{X:-$\\\n(mysql -psecret)}", "sh -c 'echo $\\\n(mysql -psecret)'", "echo \"$\\\n(mysql -psecret)\"", "cat <\\\n<E\n$\\\n(mysql -psecret)\nE",
		"echo \xff",
		// Additional CLI password forms, SQL password clauses, uppercase *PASS names,
		// and Bash 5.2 $(... <<E; ...) parser-differential refusal (platform-7rni.10.101.10).
		"useradd -m -p '$6$salt$hash' alice", "usermod -p secret alice",
		"docker login -u alice -p secret registry.example", "docker -H unix:///var/run/docker.sock login -psecret registry.example", "podman login -p secret registry.example", "podman --runtime crun login -p secret registry.example",
		"ldapsearch -x -D cn=admin -w secret -b dc=example", "ldapmodify -xwsecret -f mod.ldif", "ldappasswd -x -a oldpw -s newpw",
		"smbclient //files/share -U alice%secret -c ls", "smbclient //files/share --user=alice%secret", "smbclient //files/share secret -U alice",
		"nmcli dev wifi connect HomeSSID password hunter2", "nmcli con mod home wifi-sec.psk hunter2",
		"psql -c \"ALTER USER app WITH PASSWORD 'secret'\"", "psql -c \"ALTER USER app WITH PASSWORD E'secret'\"", "mysql -e \"CREATE USER 'a'@'%' IDENTIFIED BY 'secret'\"", "mysql -e \"SET PASSWORD FOR 'a'@'%' = 'secret'\"",
		"DBPASS=secret ./migrate", "PGPASS=secret psql", "ROOTPASS=secret ./setup",
		"echo $(cat <<E; mysql; -psecret\nhello\nE\n)", "echo $(cat <<E\nhello\nE\n; ls)", "cat <(cat <<E; mysql; -psecret\nhello\nE\n)",
	} {
		if text, err := ReceiptCommand(command); !errors.Is(err, ErrCommandNotShowable) || text != "" {
			t.Errorf("%q starts, shown as %q", command, text)
		}
	}

	// Non-credentials that look near the added forms stay allowed.
	for _, allowed := range []string{
		"docker run -p 8080:80 nginx",
		"podman run -p 127.0.0.1:8080:80 nginx",
		"docker login -u alice --password-stdin registry.example",
		"smbclient -L //files -N",
		"nmcli dev status",
		"BYPASS=1 ./migrate",
		"AUTH_BYPASS=1 ./migrate",
		"psql -c \"ALTER USER app WITH PASSWORD '$NEW_PW'\"",
		"echo $(cat <<E\nhello\nE\n)",
	} {
		if text, err := ReceiptCommand(allowed); err != nil || text == "" {
			t.Errorf("harmless command %q was refused: %v", allowed, err)
		}
	}
}
