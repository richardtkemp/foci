package agent

// TriggerScheduledCheck is the trigger of a scheduled check's turns (#3504,
// foci_check): the report a red or failed check opens its chat with, and the
// notice that the user denied a check. [meta] via= shows it as "check". Like
// a wake it is a work turn (the user may steer into it) and a medium-tier
// automated call.
const TriggerScheduledCheck = "scheduled_check"
