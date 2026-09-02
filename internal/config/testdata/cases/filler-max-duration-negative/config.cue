// Zero maxDuration is the default and means never declare the channel dead,
// which is what a 24/7 FAST channel wants. Negative is a deadline that has
// already passed on the tick the fill opens, so the channel alarms and is
// declared dead having published no slate at all.
channels: news: filler: maxDuration: "-30s"
