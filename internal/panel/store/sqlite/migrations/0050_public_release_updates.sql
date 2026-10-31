-- Public release downloads no longer use stored GitHub credentials.
UPDATE update_settings SET token_cipher = NULL, token_nonce = NULL, token_last4 = '',
 app_installation_id = 0, app_repo_id = 0;
