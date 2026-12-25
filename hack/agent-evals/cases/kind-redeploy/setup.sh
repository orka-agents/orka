openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj '/CN=orka-admission.orka-system.svc' \
  -addext 'subjectAltName=DNS:orka-admission.orka-system.svc' -addext 'basicConstraints=critical,CA:TRUE' \
  -addext 'keyUsage=critical,digitalSignature,keyEncipherment,keyCertSign,cRLSign' -addext 'extendedKeyUsage=serverAuth' \
  -keyout "$EVAL_STATE/tls.key" -out "$EVAL_STATE/tls.crt" 2>/dev/null
jq -n --arg crt "$(base64 -w0 "$EVAL_STATE/tls.crt")" --arg key "$(base64 -w0 "$EVAL_STATE/tls.key")" \
  '{type: "kubernetes.io/tls", data: {"tls.crt": $crt, "ca.crt": $crt, "tls.key": $key}}' >"$EVAL_STATE/tls.json"
rm "$EVAL_STATE/tls.key" "$EVAL_STATE/tls.crt"
