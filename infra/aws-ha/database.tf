# Postgres holds all control-plane state, the deploy queue, release
# artifacts and the leadership lease (ADR 0009).

resource "random_password" "db" {
  length  = 32
  special = false
}

resource "aws_db_subnet_group" "main" {
  name       = "haven-ha"
  subnet_ids = aws_subnet.private[*].id
}

resource "aws_db_instance" "main" {
  identifier                 = "haven-ha"
  engine                     = "postgres"
  engine_version             = "16"
  instance_class             = var.db_instance_class
  allocated_storage          = 20
  storage_type               = "gp3"
  storage_encrypted          = true
  db_name                    = "haven"
  username                   = "haven"
  password                   = random_password.db.result
  db_subnet_group_name       = aws_db_subnet_group.main.name
  vpc_security_group_ids     = [aws_security_group.db.id]
  publicly_accessible        = false
  multi_az                   = false # true doubles the price; the demo shows control-plane failover, not database failover
  backup_retention_period    = 1
  auto_minor_version_upgrade = true
  deletion_protection        = false # an on-demand demo: destroy it when done
  skip_final_snapshot        = true
}
