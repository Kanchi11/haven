# Every machine must share the platform's keys (auth.Secrets). They are
# made here and kept in Parameter Store, encrypted; Terraform state holds
# them too, so keep the state private (it is git-ignored).

resource "random_bytes" "session_key" {
  length = 32
}

resource "random_bytes" "master_key" {
  length = 32
}

resource "random_password" "internal_token" {
  length  = 32
  special = false
}

resource "random_password" "node_token" {
  length  = 32
  special = false
}

resource "aws_ssm_parameter" "keys" {
  name = "/haven-ha/secrets-json"
  type = "SecureString"
  value = jsonencode({
    session_key    = random_bytes.session_key.base64
    internal_token = "hvi_${random_password.internal_token.result}"
    master_key     = random_bytes.master_key.base64
    node_token     = "hvnode_${random_password.node_token.result}"
  })
}

resource "aws_ssm_parameter" "db_url" {
  name  = "/haven-ha/postgres-url"
  type  = "SecureString"
  value = "postgres://haven:${random_password.db.result}@${aws_db_instance.main.address}:5432/haven?sslmode=require"
}
