package secrets

import (
	"errors"
	"strings"
	"testing"
)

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
