# Email when spending (counted before credits, so it shows what the credits
# are being used for) passes each threshold this month.
resource "aws_budgets_budget" "monthly" {
  name         = "haven-monthly"
  budget_type  = "COST"
  limit_amount = tostring(max(var.budget_alerts_usd...))
  limit_unit   = "USD"
  time_unit    = "MONTHLY"

  cost_types {
    include_credit = false
    include_refund = false
  }

  dynamic "notification" {
    for_each = var.budget_alerts_usd
    content {
      comparison_operator        = "GREATER_THAN"
      notification_type          = "ACTUAL"
      threshold                  = notification.value
      threshold_type             = "ABSOLUTE_VALUE"
      subscriber_email_addresses = [var.alert_email]
    }
  }
}
