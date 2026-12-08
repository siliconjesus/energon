"""Browser-flow test for energon single sign-on against a local Keycloak (see run.sh)."""
import html, re, sys, urllib.parse, urllib.request, urllib.error, http.cookiejar
HUB = "http://127.0.0.1:8091"
ok = True
def check(cond, msg):
    global ok
    print(("PASS " if cond else "FAIL ") + msg)
    ok &= bool(cond)

def browser():
    class LocalhostIsSecure(http.cookiejar.DefaultCookiePolicy):
        # Browsers treat http://localhost as a secure context and send Secure cookies to it.
        def return_ok_secure(self, cookie, request):
            return True
    jar = http.cookiejar.CookieJar(policy=LocalhostIsSecure())
    op = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))
    def go(url, data=None, origin=True):
        req = urllib.request.Request(url if url.startswith("http") else HUB + url,
                                     data=urllib.parse.urlencode(data).encode() if data is not None else None)
        if data is not None and origin and req.full_url.startswith(HUB):
            req.add_header("Origin", HUB if origin is True else origin)
        try:
            r = op.open(req)
            return r.status, r.geturl(), r.read().decode()
        except urllib.error.HTTPError as e:
            return e.code, e.geturl(), e.read().decode()
    return go

def login(go, user, pw, start="/jobs/new"):
    st, url, body = go(start)
    assert "/login?next=" in url and "Sign in with your lab account" in body, (st, url)
    st, url, body = go("/auth/start?next=" + urllib.parse.quote(start))
    assert "localhost:8180" in url, url
    action = html.unescape(re.search(r'<form[^>]*id="kc-form-login"[^>]*action="([^"]+)"', body).group(1))
    return go(action, {"username": user, "password": pw, "credentialId": ""})

# alice: energon-users
a = browser()
st, url, body = login(a, "alice", "alicepw")
check(st == 200 and url == HUB + "/jobs/new" and "Alice Test" in body and "· admin" not in body, f"alice signs in and returns to /jobs/new ({st} {url})")
st, url, _ = a("/jobs", {"kind": "container", "image": "x", "command": "true"})
alice_job = url.rsplit("/", 1)[1]
st, _, body = a("/jobs/" + alice_job)
check("Submitted by</th><td>alice" in body and ">Cancel<" in body, "alice's job records her as owner; she may cancel it")
st, _, _ = a("/workers", {"name": "sneaky"})
check(st == 403, f"alice cannot add a worker ({st})")
st, _, body = a("/workers")
check("Add a worker" not in body and "Only energon admins" in body, "alice sees the workers page read-only")

# bob: energon-admins
b = browser()
st, url, body = login(b, "bob", "bobpw", "/workers")
check(st == 200 and "Bob Test · admin" in body and "Add a worker" in body, "bob signs in as admin and sees worker controls")
st, _, body = b("/jobs/" + alice_job)
check(">Cancel<" in body, "bob (admin) may cancel alice's job")
bob_job = b("/jobs", {"kind": "container", "image": "y"})[1].rsplit("/", 1)[1]
st, _, _ = a("/jobs/" + bob_job + "/cancel", {})
check(st == 403, f"alice cannot cancel bob's job ({st})")
st, _, _ = b("/jobs/" + alice_job + "/cancel", {})
check(st == 200, "bob cancels alice's job")

# a cross-site form post riding on bob's valid session is refused
st, _, _ = b("/jobs/" + bob_job + "/cancel", {}, origin="http://evil.example")
check(st == 403, f"cross-site POST with a valid session refused ({st})")

# eve: in neither group
e = browser()
st, url, body = login(e, "eve", "evepw")
check(st == 403 and "not in the energon-users or energon-admins group" in body, f"eve is refused ({st})")
st, url, _ = e("/")
check("/login" in url, "eve has no session afterwards")

# forged state
f = browser()
f("/auth/start")
st, _, body = f("/auth/callback?state=forged&code=whatever")
check(st == 403 and "state did not match" in body, f"forged state rejected ({st})")

# logout goes to Keycloak's end-session endpoint and clears the hub session
st, url, body = a("/logout", {})
check("localhost:8180/realms/lab/protocol/openid-connect/logout" in url, f"logout goes to Keycloak ({url[:80]})")
st, url, _ = a("/")
check("/login" in url, "alice's hub session is gone after logout")

# break-glass password
g = browser()
st, url, body = g("/login", {"password": "breakglass", "next": "/workers"})
check(url == HUB + "/workers" and "admin (password) · admin" in body, "break-glass password still works")
st, url, body = browser()("/login", {"password": "wrong"})
check("Wrong password" in body, "wrong password refused")
sys.exit(0 if ok else 1)
