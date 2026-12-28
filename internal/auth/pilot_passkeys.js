const button = document.querySelector("[data-passkey-action]");
const result = document.getElementById("passkey-result");

if (button && result) {
  const action = button.dataset.passkeyAction;
  const register = action === "register";
  const parseOptions = register
    ? globalThis.PublicKeyCredential?.parseCreationOptionsFromJSON
    : globalThis.PublicKeyCredential?.parseRequestOptionsFromJSON;

  if (!parseOptions || !navigator.credentials || !PublicKeyCredential.prototype.toJSON) {
    result.textContent = "This browser does not support passkeys on this page.";
  } else {
    button.hidden = false;
    button.addEventListener("click", async () => {
      button.disabled = true;
      result.textContent = "";
      try {
        const path = "/auth/pilot/passkeys/" + action;
        const headers = {
          "Content-Type": "application/json",
          "X-CSRF-Token": button.dataset.csrf,
        };
        const start = await fetch(path + "/options", { method: "POST", headers, body: "{}" });
        if (!start.ok) throw new Error("Passkey options rejected");
        const { publicKey } = await start.json();
        const options = { publicKey: parseOptions.call(PublicKeyCredential, publicKey) };
        const credential = register
          ? await navigator.credentials.create(options)
          : await navigator.credentials.get(options);
        if (!credential) throw new Error("No passkey provided");

        const finish = await fetch(path + "/finish", {
          method: "POST",
          headers,
          body: JSON.stringify(credential.toJSON()),
        });
        if (!finish.ok) throw new Error("Passkey verification rejected");
        location.assign(register ? "/auth/pilot/security" : "/");
      } catch {
        result.textContent = register
          ? "The passkey could not be added. Try again."
          : "The passkey could not be verified. Try again or use an authenticator code.";
      } finally {
        button.disabled = false;
      }
    });
  }
}
