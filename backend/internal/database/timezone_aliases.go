package database

// GENERATED from the IANA tzdb `backward` file (the canonical list of renamed and
// merged zone names). Source:
// https://raw.githubusercontent.com/eggert/tz/main/backward — fetched 21-09-2026,
// 252 Link entries. Regenerate from that file; do not hand-edit individual rows.
//
// 🔴 WHY THIS EXISTS (21-09-2026). Browsers report the LINK name, not the canonical one,
// and this server's Postgres carries only canonical names. Chrome 145 returns
// `Asia/Calcutta` even when the operating system zone is set to `Asia/Kolkata` — there is
// no browser-side workaround — so every Chrome user in India, Ukraine and Vietnam was
// refused at site creation with a 400 they could not act on. Measured against this
// production Postgres on the day of generation: **109 of these 252 aliases are
// absent from `pg_timezone_names`**, and **every canonical target is present**. That second
// number is the safety property: normalising can only move a value from unresolvable to
// resolvable, never the reverse. Assert it again after any Postgres upgrade.
//
// ⚠️ Canonicalisation is applied on WRITE, so the column holds the canonical name and the
// 38 queries that bucket by `AT TIME ZONE <site tz>` keep working. It is NOT applied on
// read: rows written before this existed keep whatever they were given, which is why
// SafeTimezoneLiteral stays as the sink-side guard.
var timezoneAliases = map[string]string{
	"Africa/Accra":                     "Africa/Abidjan",
	"Africa/Addis_Ababa":               "Africa/Nairobi",
	"Africa/Asmara":                    "Africa/Nairobi",
	"Africa/Asmera":                    "Africa/Nairobi", // absent from pg_timezone_names
	"Africa/Bamako":                    "Africa/Abidjan",
	"Africa/Bangui":                    "Africa/Lagos",
	"Africa/Banjul":                    "Africa/Abidjan",
	"Africa/Blantyre":                  "Africa/Maputo",
	"Africa/Brazzaville":               "Africa/Lagos",
	"Africa/Bujumbura":                 "Africa/Maputo",
	"Africa/Conakry":                   "Africa/Abidjan",
	"Africa/Dakar":                     "Africa/Abidjan",
	"Africa/Dar_es_Salaam":             "Africa/Nairobi",
	"Africa/Djibouti":                  "Africa/Nairobi",
	"Africa/Douala":                    "Africa/Lagos",
	"Africa/Freetown":                  "Africa/Abidjan",
	"Africa/Gaborone":                  "Africa/Maputo",
	"Africa/Harare":                    "Africa/Maputo",
	"Africa/Kampala":                   "Africa/Nairobi",
	"Africa/Kigali":                    "Africa/Maputo",
	"Africa/Kinshasa":                  "Africa/Lagos",
	"Africa/Libreville":                "Africa/Lagos",
	"Africa/Lome":                      "Africa/Abidjan",
	"Africa/Luanda":                    "Africa/Lagos",
	"Africa/Lubumbashi":                "Africa/Maputo",
	"Africa/Lusaka":                    "Africa/Maputo",
	"Africa/Malabo":                    "Africa/Lagos",
	"Africa/Maseru":                    "Africa/Johannesburg",
	"Africa/Mbabane":                   "Africa/Johannesburg",
	"Africa/Mogadishu":                 "Africa/Nairobi",
	"Africa/Niamey":                    "Africa/Lagos",
	"Africa/Nouakchott":                "Africa/Abidjan",
	"Africa/Ouagadougou":               "Africa/Abidjan",
	"Africa/Porto-Novo":                "Africa/Lagos",
	"Africa/Timbuktu":                  "Africa/Abidjan",
	"America/Anguilla":                 "America/Puerto_Rico",
	"America/Antigua":                  "America/Puerto_Rico",
	"America/Argentina/ComodRivadavia": "America/Argentina/Catamarca", // absent from pg_timezone_names
	"America/Aruba":                    "America/Puerto_Rico",
	"America/Atikokan":                 "America/Panama",
	"America/Atka":                     "America/Adak",
	"America/Blanc-Sablon":             "America/Puerto_Rico",
	"America/Buenos_Aires":             "America/Argentina/Buenos_Aires", // absent from pg_timezone_names
	"America/Catamarca":                "America/Argentina/Catamarca",    // absent from pg_timezone_names
	"America/Cayman":                   "America/Panama",
	"America/Coral_Harbour":            "America/Panama",
	"America/Cordoba":                  "America/Argentina/Cordoba", // absent from pg_timezone_names
	"America/Creston":                  "America/Phoenix",
	"America/Curacao":                  "America/Puerto_Rico",
	"America/Dominica":                 "America/Puerto_Rico",
	"America/Ensenada":                 "America/Tijuana",
	"America/Fort_Wayne":               "America/Indiana/Indianapolis", // absent from pg_timezone_names
	"America/Godthab":                  "America/Nuuk",                 // absent from pg_timezone_names
	"America/Grenada":                  "America/Puerto_Rico",
	"America/Guadeloupe":               "America/Puerto_Rico",
	"America/Indianapolis":             "America/Indiana/Indianapolis", // absent from pg_timezone_names
	"America/Jujuy":                    "America/Argentina/Jujuy",      // absent from pg_timezone_names
	"America/Knox_IN":                  "America/Indiana/Knox",         // absent from pg_timezone_names
	"America/Kralendijk":               "America/Puerto_Rico",
	"America/Louisville":               "America/Kentucky/Louisville", // absent from pg_timezone_names
	"America/Lower_Princes":            "America/Puerto_Rico",
	"America/Marigot":                  "America/Puerto_Rico",
	"America/Mendoza":                  "America/Argentina/Mendoza", // absent from pg_timezone_names
	"America/Montreal":                 "America/Toronto",
	"America/Montserrat":               "America/Puerto_Rico",
	"America/Nassau":                   "America/Toronto",
	"America/Nipigon":                  "America/Toronto",
	"America/Pangnirtung":              "America/Iqaluit",
	"America/Port_of_Spain":            "America/Puerto_Rico",
	"America/Porto_Acre":               "America/Rio_Branco",
	"America/Rainy_River":              "America/Winnipeg",
	"America/Rosario":                  "America/Argentina/Cordoba", // absent from pg_timezone_names
	"America/Santa_Isabel":             "America/Tijuana",
	"America/Shiprock":                 "America/Denver",
	"America/St_Barthelemy":            "America/Puerto_Rico",
	"America/St_Kitts":                 "America/Puerto_Rico",
	"America/St_Lucia":                 "America/Puerto_Rico",
	"America/St_Thomas":                "America/Puerto_Rico",
	"America/St_Vincent":               "America/Puerto_Rico",
	"America/Thunder_Bay":              "America/Toronto",
	"America/Tortola":                  "America/Puerto_Rico",
	"America/Virgin":                   "America/Puerto_Rico",
	"America/Yellowknife":              "America/Edmonton",
	"Antarctica/DumontDUrville":        "Pacific/Port_Moresby",
	"Antarctica/McMurdo":               "Pacific/Auckland",
	"Antarctica/South_Pole":            "Pacific/Auckland", // absent from pg_timezone_names
	"Antarctica/Syowa":                 "Asia/Riyadh",
	"Arctic/Longyearbyen":              "Europe/Berlin",
	"Asia/Aden":                        "Asia/Riyadh",
	"Asia/Ashkhabad":                   "Asia/Ashgabat", // absent from pg_timezone_names
	"Asia/Bahrain":                     "Asia/Qatar",
	"Asia/Brunei":                      "Asia/Kuching",
	"Asia/Calcutta":                    "Asia/Kolkata",     // absent from pg_timezone_names
	"Asia/Choibalsan":                  "Asia/Ulaanbaatar", // absent from pg_timezone_names
	"Asia/Chongqing":                   "Asia/Shanghai",
	"Asia/Chungking":                   "Asia/Shanghai", // absent from pg_timezone_names
	"Asia/Dacca":                       "Asia/Dhaka",    // absent from pg_timezone_names
	"Asia/Harbin":                      "Asia/Shanghai",
	"Asia/Istanbul":                    "Europe/Istanbul",
	"Asia/Kashgar":                     "Asia/Urumqi",
	"Asia/Katmandu":                    "Asia/Kathmandu", // absent from pg_timezone_names
	"Asia/Kuala_Lumpur":                "Asia/Singapore",
	"Asia/Kuwait":                      "Asia/Riyadh",
	"Asia/Macao":                       "Asia/Macau", // absent from pg_timezone_names
	"Asia/Muscat":                      "Asia/Dubai",
	"Asia/Phnom_Penh":                  "Asia/Bangkok",
	"Asia/Rangoon":                     "Asia/Yangon",      // absent from pg_timezone_names
	"Asia/Saigon":                      "Asia/Ho_Chi_Minh", // absent from pg_timezone_names
	"Asia/Tel_Aviv":                    "Asia/Jerusalem",
	"Asia/Thimbu":                      "Asia/Thimphu",     // absent from pg_timezone_names
	"Asia/Ujung_Pandang":               "Asia/Makassar",    // absent from pg_timezone_names
	"Asia/Ulan_Bator":                  "Asia/Ulaanbaatar", // absent from pg_timezone_names
	"Asia/Vientiane":                   "Asia/Bangkok",
	"Atlantic/Faeroe":                  "Atlantic/Faroe", // absent from pg_timezone_names
	"Atlantic/Jan_Mayen":               "Europe/Berlin",
	"Atlantic/Reykjavik":               "Africa/Abidjan",
	"Atlantic/St_Helena":               "Africa/Abidjan",
	"Australia/ACT":                    "Australia/Sydney", // absent from pg_timezone_names
	"Australia/Canberra":               "Australia/Sydney",
	"Australia/Currie":                 "Australia/Hobart",
	"Australia/LHI":                    "Australia/Lord_Howe", // absent from pg_timezone_names
	"Australia/NSW":                    "Australia/Sydney",    // absent from pg_timezone_names
	"Australia/North":                  "Australia/Darwin",    // absent from pg_timezone_names
	"Australia/Queensland":             "Australia/Brisbane",  // absent from pg_timezone_names
	"Australia/South":                  "Australia/Adelaide",  // absent from pg_timezone_names
	"Australia/Tasmania":               "Australia/Hobart",    // absent from pg_timezone_names
	"Australia/Victoria":               "Australia/Melbourne", // absent from pg_timezone_names
	"Australia/West":                   "Australia/Perth",     // absent from pg_timezone_names
	"Australia/Yancowinna":             "Australia/Broken_Hill",
	"Brazil/Acre":                      "America/Rio_Branco", // absent from pg_timezone_names
	"Brazil/DeNoronha":                 "America/Noronha",    // absent from pg_timezone_names
	"Brazil/East":                      "America/Sao_Paulo",  // absent from pg_timezone_names
	"Brazil/West":                      "America/Manaus",     // absent from pg_timezone_names
	"CET":                              "Europe/Brussels",    // absent from pg_timezone_names
	"Canada/Atlantic":                  "America/Halifax",    // absent from pg_timezone_names
	"Canada/Central":                   "America/Winnipeg",   // absent from pg_timezone_names
	"Canada/Eastern":                   "America/Toronto",    // absent from pg_timezone_names
	"Canada/Mountain":                  "America/Edmonton",   // absent from pg_timezone_names
	"Canada/Newfoundland":              "America/St_Johns",   // absent from pg_timezone_names
	"Canada/Pacific":                   "America/Vancouver",  // absent from pg_timezone_names
	"Canada/Saskatchewan":              "America/Regina",     // absent from pg_timezone_names
	"Canada/Yukon":                     "America/Whitehorse", // absent from pg_timezone_names
	"Chile/Continental":                "America/Santiago",   // absent from pg_timezone_names
	"Chile/EasterIsland":               "Pacific/Easter",     // absent from pg_timezone_names
	"Cuba":                             "America/Havana",     // absent from pg_timezone_names
	"EET":                              "Europe/Athens",      // absent from pg_timezone_names
	"EST":                              "America/Panama",     // absent from pg_timezone_names
	"Egypt":                            "Africa/Cairo",       // absent from pg_timezone_names
	"Eire":                             "Europe/Dublin",      // absent from pg_timezone_names
	"Etc/GMT+0":                        "Etc/GMT",
	"Etc/GMT-0":                        "Etc/GMT",
	"Etc/GMT0":                         "Etc/GMT",
	"Etc/Greenwich":                    "Etc/GMT",
	"Etc/UCT":                          "Etc/UTC",
	"Etc/Universal":                    "Etc/UTC",
	"Etc/Zulu":                         "Etc/UTC",
	"Europe/Amsterdam":                 "Europe/Brussels",
	"Europe/Belfast":                   "Europe/London",
	"Europe/Bratislava":                "Europe/Prague",
	"Europe/Busingen":                  "Europe/Zurich",
	"Europe/Copenhagen":                "Europe/Berlin",
	"Europe/Guernsey":                  "Europe/London",
	"Europe/Isle_of_Man":               "Europe/London",
	"Europe/Jersey":                    "Europe/London",
	"Europe/Kiev":                      "Europe/Kyiv", // absent from pg_timezone_names
	"Europe/Ljubljana":                 "Europe/Belgrade",
	"Europe/Luxembourg":                "Europe/Brussels",
	"Europe/Mariehamn":                 "Europe/Helsinki",
	"Europe/Monaco":                    "Europe/Paris",
	"Europe/Nicosia":                   "Asia/Nicosia",
	"Europe/Oslo":                      "Europe/Berlin",
	"Europe/Podgorica":                 "Europe/Belgrade",
	"Europe/San_Marino":                "Europe/Rome",
	"Europe/Sarajevo":                  "Europe/Belgrade",
	"Europe/Skopje":                    "Europe/Belgrade",
	"Europe/Stockholm":                 "Europe/Berlin",
	"Europe/Tiraspol":                  "Europe/Chisinau",
	"Europe/Uzhgorod":                  "Europe/Kyiv", // absent from pg_timezone_names
	"Europe/Vaduz":                     "Europe/Zurich",
	"Europe/Vatican":                   "Europe/Rome",
	"Europe/Zagreb":                    "Europe/Belgrade",
	"Europe/Zaporozhye":                "Europe/Kyiv",      // absent from pg_timezone_names
	"GB":                               "Europe/London",    // absent from pg_timezone_names
	"GB-Eire":                          "Europe/London",    // absent from pg_timezone_names
	"GMT+0":                            "Etc/GMT",          // absent from pg_timezone_names
	"GMT-0":                            "Etc/GMT",          // absent from pg_timezone_names
	"GMT0":                             "Etc/GMT",          // absent from pg_timezone_names
	"Greenwich":                        "Etc/GMT",          // absent from pg_timezone_names
	"HST":                              "Pacific/Honolulu", // absent from pg_timezone_names
	"Hongkong":                         "Asia/Hong_Kong",   // absent from pg_timezone_names
	"Iceland":                          "Africa/Abidjan",   // absent from pg_timezone_names
	"Indian/Antananarivo":              "Africa/Nairobi",
	"Indian/Christmas":                 "Asia/Bangkok",
	"Indian/Cocos":                     "Asia/Yangon",
	"Indian/Comoro":                    "Africa/Nairobi",
	"Indian/Kerguelen":                 "Indian/Maldives",
	"Indian/Mahe":                      "Asia/Dubai",
	"Indian/Mayotte":                   "Africa/Nairobi",
	"Indian/Reunion":                   "Asia/Dubai",
	"Iran":                             "Asia/Tehran",         // absent from pg_timezone_names
	"Israel":                           "Asia/Jerusalem",      // absent from pg_timezone_names
	"Jamaica":                          "America/Jamaica",     // absent from pg_timezone_names
	"Japan":                            "Asia/Tokyo",          // absent from pg_timezone_names
	"Kwajalein":                        "Pacific/Kwajalein",   // absent from pg_timezone_names
	"Libya":                            "Africa/Tripoli",      // absent from pg_timezone_names
	"MET":                              "Europe/Brussels",     // absent from pg_timezone_names
	"MST":                              "America/Phoenix",     // absent from pg_timezone_names
	"Mexico/BajaNorte":                 "America/Tijuana",     // absent from pg_timezone_names
	"Mexico/BajaSur":                   "America/Mazatlan",    // absent from pg_timezone_names
	"Mexico/General":                   "America/Mexico_City", // absent from pg_timezone_names
	"NZ":                               "Pacific/Auckland",    // absent from pg_timezone_names
	"NZ-CHAT":                          "Pacific/Chatham",     // absent from pg_timezone_names
	"Navajo":                           "America/Denver",      // absent from pg_timezone_names
	"PRC":                              "Asia/Shanghai",       // absent from pg_timezone_names
	"Pacific/Chuuk":                    "Pacific/Port_Moresby",
	"Pacific/Enderbury":                "Pacific/Kanton", // absent from pg_timezone_names
	"Pacific/Funafuti":                 "Pacific/Tarawa",
	"Pacific/Johnston":                 "Pacific/Honolulu",
	"Pacific/Majuro":                   "Pacific/Tarawa",
	"Pacific/Midway":                   "Pacific/Pago_Pago",
	"Pacific/Pohnpei":                  "Pacific/Guadalcanal",
	"Pacific/Ponape":                   "Pacific/Guadalcanal", // absent from pg_timezone_names
	"Pacific/Saipan":                   "Pacific/Guam",
	"Pacific/Samoa":                    "Pacific/Pago_Pago",
	"Pacific/Truk":                     "Pacific/Port_Moresby", // absent from pg_timezone_names
	"Pacific/Wake":                     "Pacific/Tarawa",
	"Pacific/Wallis":                   "Pacific/Tarawa",
	"Pacific/Yap":                      "Pacific/Port_Moresby",
	"Poland":                           "Europe/Warsaw",                // absent from pg_timezone_names
	"Portugal":                         "Europe/Lisbon",                // absent from pg_timezone_names
	"ROC":                              "Asia/Taipei",                  // absent from pg_timezone_names
	"ROK":                              "Asia/Seoul",                   // absent from pg_timezone_names
	"Singapore":                        "Asia/Singapore",               // absent from pg_timezone_names
	"Turkey":                           "Europe/Istanbul",              // absent from pg_timezone_names
	"UCT":                              "Etc/UTC",                      // absent from pg_timezone_names
	"US/Alaska":                        "America/Anchorage",            // absent from pg_timezone_names
	"US/Aleutian":                      "America/Adak",                 // absent from pg_timezone_names
	"US/Arizona":                       "America/Phoenix",              // absent from pg_timezone_names
	"US/Central":                       "America/Chicago",              // absent from pg_timezone_names
	"US/East-Indiana":                  "America/Indiana/Indianapolis", // absent from pg_timezone_names
	"US/Eastern":                       "America/New_York",             // absent from pg_timezone_names
	"US/Hawaii":                        "Pacific/Honolulu",             // absent from pg_timezone_names
	"US/Indiana-Starke":                "America/Indiana/Knox",         // absent from pg_timezone_names
	"US/Michigan":                      "America/Detroit",              // absent from pg_timezone_names
	"US/Mountain":                      "America/Denver",               // absent from pg_timezone_names
	"US/Pacific":                       "America/Los_Angeles",          // absent from pg_timezone_names
	"US/Samoa":                         "Pacific/Pago_Pago",            // absent from pg_timezone_names
	"UTC":                              "Etc/UTC",
	"Universal":                        "Etc/UTC",       // absent from pg_timezone_names
	"W-SU":                             "Europe/Moscow", // absent from pg_timezone_names
	"WET":                              "Europe/Lisbon", // absent from pg_timezone_names
	"Zulu":                             "Etc/UTC",       // absent from pg_timezone_names
}
