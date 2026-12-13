package queryclass

// utterances are the example queries whose embeddings form each tag's
// centroid. Synthetic, short, ru and en; tuning that ships with a release.
// Only domain tags that the rules cannot always catch are listed.
var utterances = []struct {
	tag   Tag
	texts []string
}{
	{TagCodeWordPress, []string{
		"how to register a custom post type in a theme", "customize the block editor for a plugin",
		"как добавить свой тип записи в плагине", "хук для изменения запроса постов",
	}},
	{TagCodeClaude, []string{
		"write a hook that runs before a tool call in the coding agent", "how to package agent skills as a plugin",
		"как настроить хуки для кодового агента", "написать навык для агента",
	}},
	{TagCodeRepo, []string{
		"is there an open source project that does this", "find a maintained package that parses feeds",
		"найди проект с открытым кодом для парсинга", "какой пакет лучше подойдёт для очередей",
	}},
	{TagCodeModel, []string{
		"which open weights model fits on a laptop", "small multilingual embedding model for search",
		"какая открытая модель лучше всего распознаёт речь", "компактная модель для классификации текста",
	}},
	{TagCodeLibDocs, []string{
		"how to use hooks for state in a frontend framework", "configure routing middleware in a web framework",
		"как настроить маршрутизацию во фреймворке", "пример запроса к базе через orm",
	}},
	{TagFinance, []string{
		"how will interest rates affect the market this quarter", "quarterly earnings of a listed company",
		"как изменится курс валюты после решения регулятора", "прибыль компании за квартал",
	}},
	{TagSPB, []string{
		"what to do on the weekend in the northern capital of russia", "white nights bridges schedule",
		"куда сходить в выходные в городе на неве", "когда разводят мосты ночью",
	}},
	{TagAcademic, []string{
		"recent study on the effect of sleep on memory", "survey of methods for protein structure prediction",
		"обзор методов в статье по машинному обучению", "результаты клинического исследования",
	}},
	{TagSocial, []string{
		"what people are saying about the new phone in the community", "viral video everyone is sharing",
		"что обсуждают в сообществе про новый телефон", "популярный ролик в соцсетях",
	}},
	{TagNews, []string{
		"what happened overnight in the world", "latest headlines from the capital",
		"что произошло этой ночью в мире", "главные события дня",
	}},
	{TagShopping, []string{
		"where can I get a good deal on a laptop", "compare store prices for headphones",
		"где выгодно взять ноутбук", "сравнить цены на наушники в магазинах",
	}},
}
