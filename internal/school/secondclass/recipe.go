package secondclass

import (
	"bytes"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"net/http"
	"strconv"
)

// Recipe 是一条请求配方（规格 §6.3 的字段集）。
//
// 字段名与 JSON 形状直接对应 §6.3，外加 §6.4 参数槽位、§6.5 文件字段、
// §6.6 必需请求头、§6.7 多跳 steps。相对教务侧**不含** parser/cookies/session：
// 二课是 JSON API、凭据在 header、后端不建会话（探索笔记「不要照抄」第 1 条）。
//
// URL 与 Path 同时下发（与教务 address 同形）：
//   - URL 是完整可请求地址，客户端直接用它，不必知道 host；
//   - Path 保留，供需要按上游原样做日志/审计/对账的调用方参考。
//
// 两个字段都由 RecipeFor / RecipeForID 在查表时填，配方表内部只写 Path，
// 避免同一地址在两处各写一遍而漂移。
type Recipe struct {
	ID          string         `json:"id"`
	Target      string         `json:"target"`
	Method      string         `json:"method"`
	URL         string         `json:"url"`
	Path        string         `json:"path"`
	ContentType string         `json:"contentType"`
	Auth        RecipeAuth     `json:"auth"`
	Params      []RecipeParam  `json:"params"`
	Fields      []RecipeField  `json:"fields"`
	Headers     []RecipeHeader `json:"headers"`
	Steps       []RecipeStep   `json:"steps,omitempty"`
}

// RecipeAuth 表达凭据放哪、叫什么、谁提供。from 恒为 client（后端不持有凭据）。
type RecipeAuth struct {
	In   string `json:"in"`
	Name string `json:"name"`
	From string `json:"from"`
}

// RecipeParam 是一个参数槽位（规格 §6.4）。只给名字与来源，不给值。
type RecipeParam struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Origin   string `json:"origin"` // client_local | fixed | optional
	Note     string `json:"note,omitempty"`
}

// RecipeField 是 multipart 文件字段（规格 §6.5）。A 组读配方用不到，恒空数组。
type RecipeField struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Kind     string `json:"kind"`
	Note     string `json:"note,omitempty"`
}

// RecipeHeader 是必需请求头（规格 §6.6）。value 为固定常量；client_local 的头
// （client-long / client-lat）不在配方里编值，只声明名字。
type RecipeHeader struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
}

// RecipeStep 是多跳引用（规格 §6.7）。A 组读配方默认单跳，恒为空。
type RecipeStep struct {
	Ref        string            `json:"ref"`
	ParamsFrom map[string]string `json:"params_from,omitempty"`
}

// clientAuth 是全部二课配方共用的凭据声明：header x-access-token，客户端持有。
var clientAuth = RecipeAuth{In: "header", Name: "x-access-token", From: "client"}

// 规格 §6.6 实测必需的 7 个设备头。
// pu-version 等固定项给常量；client-long / client-lat 属 client_local，配方只给名字
// 不给值（GPS 坐标由客户端现场产生，后端绝不代填——规格 §6.4 硬约束）。
// 注意：x-access-token 不在 headers 里，它由 auth 表达，且值全禁入响应（规格 §3.6）。
var deviceHeaders = []RecipeHeader{
	{Name: "pu-version", Value: "12.10.0.10010599"},
	{Name: "client-dev-brand"},
	{Name: "client-dev-type"},
	{Name: "client-os-type", Value: "android"},
	{Name: "client-os-version"},
	{Name: "client-long"},
	{Name: "client-lat"},
}

// pageRecipes 是 A 组 12 个 dataType 的静态配方表（规格 §6.8 覆盖接口 + §6.3 形状）。
//
// path 取自一手契约的 A 组逐条路径，**一律是完整路径（以 / 开头）**，客户端 host + path 直接用：
//   - importCreditDetail 是 /act//credit/...（双斜杠，不得「修正」）；
//   - reportCardPreview 上游注解无前导 /，已补 /act/ 成完整路径。
//
// 「缺参不编假值」：需要客户端现场产生的参数（page/typeId/flag 等）只给槽位，
// 不给具体数值（探索笔记 §1.5 的可复用思路）。
var pageRecipes = map[DataType]Recipe{
	DataTypeSecondclassCredit: {
		ID: "secondclass.credit.getSecondActivityCredit", Target: "secondclass",
		Method: "POST", Path: "/act/credit/v1.0.0/getSecondActivityCredit",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeApplyCredit: {
		ID: "secondclass.credit.getApplyCredit", Target: "secondclass",
		Method: "POST", Path: "/act/credit/v1.0.0/getApplyCredit",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "page", Origin: "optional", Note: "分页页码"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeCreditRule: {
		ID: "secondclass.credit.getCreditRuleExplain", Target: "secondclass",
		Method: "POST", Path: "/act/credit/v1.0.0/getCreditRuleExplain",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeGoodFaithValue: {
		ID: "secondclass.credit.getGoodFaithValue", Target: "secondclass",
		Method: "POST", Path: "/act/credit/v1.0.0/getGoodFaithValue",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "page", Origin: "optional", Note: "分页页码"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeCreditRecordDetail: {
		ID: "secondclass.credit.getCreditRecordDetail", Target: "secondclass",
		Method: "POST", Path: "/act/integrate/v1.0.0/getCreditRecordDetail",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeImportCreditDetail: {
		ID: "secondclass.credit.getImportCreditDetail", Target: "secondclass",
		Method: "POST", Path: "/act//credit/v1.0.0/getImportCreditDetail",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "page", Origin: "optional", Note: "分页页码"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypePerIntegrateDetail: {
		ID: "secondclass.integrate.getPerIntegrateDetail", Target: "secondclass",
		Method: "POST", Path: "/act/integrate/v1.0.0/getPerIntegrateDetail",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeRanking: {
		ID: "secondclass.integrate.getRanking", Target: "secondclass",
		Method: "POST", Path: "/act/integrate/v1.0.0/getRanking",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "activityType", Origin: "optional", Note: "活动类型筛选"},
			{Name: "term", Origin: "optional", Note: "学期筛选"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeReportCard: {
		ID: "secondclass.reportCard.myReportCard", Target: "secondclass",
		Method: "POST", Path: "/act/integrate/v1.0.0/myReportCard",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeReportCardSetting: {
		ID: "secondclass.reportCard.settingView", Target: "secondclass",
		Method: "POST", Path: "/act/integrate/v1.0.0/reportCardSettingView",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeCreditDetailOfType: {
		ID: "secondclass.integrate.getCreditDetailOfType", Target: "secondclass",
		Method: "POST", Path: "/act/integrate/v1.0.0/getCreditDetailOfType",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "typeId", Required: true, Origin: "optional", Note: "类别 id，客户端按用户所选类别填入"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeReportCardPreview: {
		ID: "secondclass.reportCard.preview", Target: "secondclass",
		Method: "POST", Path: "/act/integrate/v1.0.1/previewReportCard",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "scoreDisplayFlag", Origin: "optional", Note: "成绩单展示标志"},
			{Name: "myChartShow", Origin: "optional", Note: "图表展示标志"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},

	DataTypeActDetail: {
		ID: "secondclass.act.getActDetail", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/getActDetail",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端按所选活动填入"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActList: {

		ID: "secondclass.act.getUserSchoolActList", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/getUserSchoolActList",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{

			{Name: "actName", Origin: "optional", Note: "活动名称关键字；留空表示不按名称过滤（实测留空可正常列全部）"},
			{Name: "page", Origin: "optional", Note: "分页页码，从 1 开始；不传默认第 1 页"},
			{Name: "sortType", Origin: "optional", Note: "排序方式：1=按结束时间，2=按开始时间；不传由服务端默认"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActMemberList: {

		ID: "secondclass.member.getActMemberList", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/getActMemberList",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端按所选活动填入"},
			{Name: "page", Origin: "client_local", Note: "分页页码，客户端现场产生"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActEvalList: {

		ID: "secondclass.eval.getActEvalList", Target: "secondclass",
		Method: "POST", Path: "/act/eval/v1.0.0/getActEvalList",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端按所选活动填入"},
			{Name: "page", Origin: "client_local", Note: "分页页码，客户端现场产生"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActTriviaList: {
		ID: "secondclass.trivia.getActTriviaList", Target: "secondclass",
		Method: "POST", Path: "/act/tidbit/v1.0.0/getActTriviaList",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端按所选活动填入"},
			{Name: "page", Origin: "client_local", Note: "分页页码，客户端现场产生"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActTypeDict: {
		ID: "secondclass.dict.getSchoolActType", Target: "secondclass",
		Method: "POST", Path: "/act/actType/v1.0.0/getSchoolActType",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActLevelDict: {
		ID: "secondclass.dict.getActLevelList", Target: "secondclass",
		Method: "POST", Path: "/act/actLevel/v1.0.0/getActLevelList",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActTagDict: {
		ID: "secondclass.dict.getActTagList", Target: "secondclass",
		Method: "POST", Path: "/act/actTag/v1.0.0/getActTagList",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActGroupDict: {
		ID: "secondclass.dict.getActGroupList", Target: "secondclass",
		Method: "POST", Path: "/act/actGroup/v1.0.0/getActGroupList",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeMyCollectList: {
		ID: "secondclass.collect.getActivityForMyCollect", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/getActivityForMyCollect",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "page", Origin: "client_local", Note: "分页页码，客户端现场产生"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeMyActList: {
		ID: "secondclass.act.getActForUserMyList", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/getActForUserMyList",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "page", Origin: "client_local", Note: "分页页码，客户端现场产生"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeCollegeClassInfo: {
		ID: "secondclass.org.getCollegeAndClassInfoByUser", Target: "secondclass",
		Method: "POST", Path: "/act/sysOrg/v1.0.0/getCollegeAndClassInfoByUser",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActStatus: {

		ID: "secondclass.act.getActStatusById", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/getActStatusById",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端按所选活动填入"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActEditDetail: {

		ID: "secondclass.act.getActivityEditDetail", Target: "secondclass",
		Method: "POST", Path: "/act/activity/v1.0.0/getActivityEditDetail",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "activityId", Required: true, Origin: "client_local", Note: "活动 id，客户端按所选活动填入"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeFirstReviewPerson: {
		ID: "secondclass.review.getFirstReviewPerson", Target: "secondclass",
		Method: "POST", Path: "/act/actconfig/v1.0.0/getFirstReviewPerson",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "gid", Required: true, Origin: "client_local", Note: "部落 id，客户端按所选部落填入"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeGpsRange: {
		ID: "secondclass.config.getGpsR", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/getGpsR",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeGroupSearchList: {
		ID: "secondclass.group.getGroupByTitle", Target: "secondclass",
		Method: "POST", Path: "/query/solrGroup/v1.0.0/getGroupByTitle",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "title", Origin: "client_local", Note: "部落名称关键字，客户端现场输入"},
			{Name: "page", Origin: "client_local", Note: "分页页码，客户端现场产生"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeImportMemberResult: {
		ID: "secondclass.scan.getImportMemberResult", Target: "secondclass",
		Method: "POST", Path: "/act/scanCode/v1.0.0/getImportMemberResult",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "uuid", Required: true, Origin: "client_local", Note: "导入批次 uuid，客户端现场产生"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeSchoolGroupDict: {

		ID: "secondclass.group.getSchoolGroup", Target: "secondclass",
		Method: "POST", Path: "/act/actconfig/v1.0.0/getSchoolGroup",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeSchoolLogo: {
		ID: "secondclass.school.getSchoolLogo", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/getSchoolLogo",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeUploadFileDetail: {
		ID: "secondclass.scan.getUploadFileDetail", Target: "secondclass",
		Method: "POST", Path: "/act/scanCode/v1.0.0/getUploadFileDetail",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "activityId", Required: true, Origin: "client_local", Note: "活动 id，客户端按所选活动填入"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeUploadResult: {
		ID: "secondclass.scan.getUploadResult", Target: "secondclass",
		Method: "POST", Path: "/act/scanCode/v1.0.0/getUploadResult",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{{Name: "uuid", Required: true, Origin: "client_local", Note: "上传批次 uuid，客户端现场产生"}},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeUserSearchList: {
		ID: "secondclass.user.getUserByName", Target: "secondclass",
		Method: "POST", Path: "/query/solrUser/v1.0.0/getUserByName",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "nameKey", Origin: "client_local", Note: "用户姓名关键字，客户端现场输入"},
			{Name: "cid", Origin: "client_local", Note: "筛选 id，客户端现场填入"},
			{Name: "sex", Origin: "client_local", Note: "性别筛选，客户端现场填入"},
			{Name: "page", Origin: "client_local", Note: "分页页码，客户端现场产生"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	DataTypeActEvaluateTagDict: {

		ID: "secondclass.dict.getActEvaluateTagList", Target: "secondclass",
		Method: "POST", Path: "/act/actTag/v1.0.0/getActEvaluateTagList",
		ContentType: "form", Auth: clientAuth, Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
}

// BaseURL 是二课平台的公网入口（无尾斜杠）。
//
// 后端零出站、不持凭据，但这不等于「不知道对方在哪」——基址是公开常量，
// 写在这里是为了把 path → 完整 URL 的拼接收在服务端一处，客户端不必认识 host
// （与教务 address 由后端产出完整地址同形）。
const BaseURL = "https://jk.sicau.edu.cn"

// absoluteURL 把配方里的 Path 拼成完整可请求地址。
//
// Path 恒以 / 开头（配方表已统一），直接接即可，不存在需要补前缀的分支。
func absoluteURL(path string) string {
	if path == "" {
		return ""
	}
	return BaseURL + path
}

// RecipeFor 按 dataType 取配方。未知类型返回 false（调用方绝不能把 :dataType 拼进别的键）。
//
// 返回前填好 URL：配方表只维护 Path，完整地址在查表时统一生成，
// 避免同一地址在表里表外写两遍而漂移。
func RecipeFor(dt DataType) (Recipe, bool) {
	r, ok := pageRecipes[dt]
	if !ok {
		return Recipe{}, false
	}
	r.URL = absoluteURL(r.Path)
	return r, true
}

// writeRecipes 是写类 14 个动作的静态配方表（#75；决策-二课写类配方契约.md §二）。
//
// 与 pageRecipes 的根本区别：写操作不经过 GET，没有「cache_miss」这个下发时机，
// 所以走独立端点 GET /school/secondclass/recipe/:recipeId，按稳定 id 取配方。
//
// 「槽位而不是值」（规格 §6.4 第一性理由）：报名/签到要的 actId、qrCodeTimestamp、
// GPS 坐标、codeTime、gpsCode 全由客户端现场产生，后端既没有值也不该有。故每条
// 参数只声明 {name, required, origin, note}，绝不编任何具体值；RecipeParam 类型本身
// 也没有存值的字段。origin 归属按参数语义：现场值一律 client_local，成绩单展示 flag
// 这类「客户端可传可不传」的配置项为 optional。
//
// path 取一手契约的逐条路径，**一律下发完整路径（以 / 开头）**，客户端直接 host + path，
// 不再由客户端补前缀。上游 APK 里有 16 条 @POST 注解不带前导 /（靠 getGsonApi("/act/")
// 的 baseUrl 拼），这里统一补成 /act/<注解值>：实测上游只有 /act/ 前缀这一种形态存在，
// 不补前缀一律 404。
// 例外是 importCreditDetail 的 /act//credit/…（上游双斜杠），保持原样不「更正」；
// 大小写拼写（signUpLong / signupLong 两种）同样不「修正」。
// Steps 全留空：默认单跳，多跳只表达「引用 + 取值路径」、不驱动控制流（§6.7）。
var writeRecipes = map[string]Recipe{

	"secondclass.activity.signInOrOutByQrCode": {
		ID: "secondclass.activity.signInOrOutByQrCode", Target: "secondclass",
		Method: "POST", Path: "/act/activity/v2.0.0/signInOrOut",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "activityId", Required: true, Origin: "client_local", Note: "活动 id，客户端按用户所选活动填入"},
			{Name: "qrCodeTimestamp", Required: true, Origin: "client_local", Note: "扫码瞬间的毫秒时间戳，必须由客户端现场生成"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.activity.signInOrOut": {
		ID: "secondclass.activity.signInOrOut", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/signInOrOut",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端按用户所选活动填入"},
			{Name: "memberId", Required: true, Origin: "client_local", Note: "成员 id，客户端现场提供"},
			{Name: "codeTime", Required: true, Origin: "client_local", Note: "扫码时刻，必须由客户端现场生成"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.member.updateStatus": {
		ID: "secondclass.member.updateStatus", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/updateActMemberStatus",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端现场提供"},
			{Name: "memberId", Required: true, Origin: "client_local", Note: "成员 id，客户端现场提供"},
			{Name: "validCode", Required: true, Origin: "client_local", Note: "校验码，客户端现场提供"},
			{Name: "gpsCode", Required: true, Origin: "client_local", Note: "GPS 校验码，必须由客户端现场生成"},
			{Name: "status", Required: true, Origin: "client_local", Note: "审核状态，客户端现场提供"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.eval.add": {
		ID: "secondclass.eval.add", Target: "secondclass",
		Method: "POST", Path: "/act/eval/v1.0.0/addActEval",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端现场提供"},
			{Name: "tags", Required: true, Origin: "client_local", Note: "评价标签，用户现场填写"},
			{Name: "content", Required: true, Origin: "client_local", Note: "评价文字，用户现场填写"},
			{Name: "score", Required: true, Origin: "client_local", Note: "评分，用户现场填写"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.activity.edit": {
		ID: "secondclass.activity.edit", Target: "secondclass",
		Method: "POST", Path: "/act/activity/v1.0.0/ActivityEdit",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "activityId", Required: true, Origin: "client_local", Note: "活动 id，客户端现场提供"},
			{Name: "signupStartTime", Required: true, Origin: "client_local", Note: "报名开始时间，客户端现场提供"},
			{Name: "signupEndTime", Required: true, Origin: "client_local", Note: "报名结束时间，客户端现场提供"},
			{Name: "startTime", Required: true, Origin: "client_local", Note: "活动开始时间，客户端现场提供"},
			{Name: "endTime", Required: true, Origin: "client_local", Note: "活动结束时间，客户端现场提供"},
			{Name: "addr", Required: true, Origin: "client_local", Note: "活动地址，客户端现场提供"},
			{Name: "signUpPlace", Required: true, Origin: "client_local", Note: "签到地点，客户端现场提供"},
			{Name: "signUpLong", Required: true, Origin: "client_local", Note: "签到点经度，必须由客户端用真实 GPS 现场生成（上游大写 U 拼写，原样保留）"},
			{Name: "signUpLat", Required: true, Origin: "client_local", Note: "签到点纬度，必须由客户端用真实 GPS 现场生成（上游大写 U 拼写，原样保留）"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.activity.updateNoFile": {
		ID: "secondclass.activity.updateNoFile", Target: "secondclass",
		Method: "POST", Path: "/act/activity/v1.0.0/updateActivity",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，客户端现场提供"},
			{Name: "title", Required: true, Origin: "client_local", Note: "活动标题，客户端现场提供"},
			{Name: "levelId", Required: true, Origin: "client_local", Note: "活动等级 id，客户端现场提供"},
			{Name: "actTypeId", Required: true, Origin: "client_local", Note: "活动类型 id，客户端现场提供"},
			{Name: "description", Required: true, Origin: "client_local", Note: "活动描述，客户端现场提供"},
			{Name: "allowClassIds", Required: true, Origin: "client_local", Note: "可见班级 id 集，客户端现场提供"},
			{Name: "allowCollegeIds", Required: true, Origin: "client_local", Note: "可见学院 id 集，客户端现场提供"},
			{Name: "signupStartTime", Required: true, Origin: "client_local", Note: "报名开始时间，客户端现场提供"},
			{Name: "signupEndTime", Required: true, Origin: "client_local", Note: "报名结束时间，客户端现场提供"},
			{Name: "startTime", Required: true, Origin: "client_local", Note: "活动开始时间，客户端现场提供"},
			{Name: "endTime", Required: true, Origin: "client_local", Note: "活动结束时间，客户端现场提供"},
			{Name: "allowUserCount", Required: true, Origin: "client_local", Note: "名额上限，客户端现场提供"},
			{Name: "addr", Required: true, Origin: "client_local", Note: "活动地址，客户端现场提供"},
			{Name: "gid", Required: true, Origin: "client_local", Note: "部落 id，客户端现场提供"},
			{Name: "tagIds", Required: true, Origin: "client_local", Note: "标签 id 集，客户端现场提供"},
			{Name: "firstCheckId", Required: true, Origin: "client_local", Note: "初审人 id，客户端现场提供"},
			{Name: "signUpType", Required: true, Origin: "client_local", Note: "报名方式，客户端现场提供"},
			{Name: "signWay", Required: true, Origin: "client_local", Note: "签到方式，客户端现场提供"},
			{Name: "signupLong", Required: true, Origin: "client_local", Note: "签到点经度，必须由客户端用真实 GPS 现场生成（上游小写 u 拼写，原样保留）"},
			{Name: "signupLat", Required: true, Origin: "client_local", Note: "签到点纬度，必须由客户端用真实 GPS 现场生成（上游小写 u 拼写，原样保留）"},
			{Name: "signUpPlace", Required: true, Origin: "client_local", Note: "签到地点，客户端现场提供"},
			{Name: "signUpR", Required: true, Origin: "client_local", Note: "签到半径，客户端现场提供"},
			{Name: "allowSignOut", Required: true, Origin: "client_local", Note: "是否允许签退，客户端现场提供"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.activity.updateWithFile": {
		ID: "secondclass.activity.updateWithFile", Target: "secondclass",
		Method: "POST", Path: "/act/activity/v1.0.0/updateActivity",
		ContentType: "multipart", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "actId", Required: true, Origin: "client_local", Note: "活动 id，multipart 文本 part，客户端现场提供"},
		},
		Fields: []RecipeField{
			{Name: "file", Required: false, Kind: "file", Note: "活动封面；客户端直传二课，后端不中转字节流"},
		},
		Headers: deviceHeaders,
	},
	"secondclass.activity.save": {
		ID: "secondclass.activity.save", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/saveActivity",
		ContentType: "multipart", Auth: clientAuth,
		Params: []RecipeParam{},
		Fields: []RecipeField{
			{Name: "file", Required: false, Kind: "file", Note: "活动封面；客户端直传二课，后端不中转字节流"},
		},
		Headers: deviceHeaders,
	},
	"secondclass.collect.update": {
		ID: "secondclass.collect.update", Target: "secondclass",
		Method: "POST", Path: "/act/activity/v1.0.0/updateActivityCollect",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "activityId", Required: true, Origin: "client_local", Note: "活动 id，客户端现场提供"},
			{Name: "collect", Required: true, Origin: "client_local", Note: "收藏/取消收藏标志，客户端现场提供"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.collect.removeAll": {
		ID: "secondclass.collect.removeAll", Target: "secondclass",
		Method: "POST", Path: "/act/actInfo/v1.0.0/removeAllMyCollectActivity",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.file.saveInfo": {
		ID: "secondclass.file.saveInfo", Target: "secondclass",
		Method: "POST", Path: "/act/scanCode/v1.0.0/saveActivityFileInfo",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "activityId", Required: true, Origin: "client_local", Note: "活动 id，客户端现场提供"},
			{Name: "uuid", Required: true, Origin: "client_local", Note: "上传批次 uuid，客户端现场提供"},
			{Name: "fileBelong", Required: true, Origin: "client_local", Note: "文件归属，客户端现场提供"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
	"secondclass.trivia.add": {
		ID: "secondclass.trivia.add", Target: "secondclass",
		Method: "POST", Path: "/act/tidbit/v1.0.0/addTrivia",
		ContentType: "multipart", Auth: clientAuth,
		Params: []RecipeParam{},
		Fields: []RecipeField{
			{Name: "file", Required: false, Kind: "file", Note: "花絮图片；客户端直传二课，后端不中转字节流"},
		},
		Headers: deviceHeaders,
	},
	"secondclass.trivia.delete": {
		ID: "secondclass.trivia.delete", Target: "secondclass",
		Method: "POST", Path: "/act/tidbit/v1.0.0/deleteTidbit",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "tidbitId", Required: true, Origin: "client_local", Note: "花絮 id，客户端现场提供"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},

	"secondclass.reportCard.saveSetting": {
		ID: "secondclass.reportCard.saveSetting", Target: "secondclass",
		Method: "POST", Path: "/act/integrate/v1.0.0/saveReportCardSetting",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{
			{Name: "totalScoreFlag", Origin: "optional", Note: "是否展示总分"},
			{Name: "classTopFlag", Origin: "optional", Note: "是否展示班级排名"},
			{Name: "majorTopFlag", Origin: "optional", Note: "是否展示专业排名"},
			{Name: "gradeTopFlag", Origin: "optional", Note: "是否展示年级排名"},
			{Name: "schoolTopFlag", Origin: "optional", Note: "是否展示全校排名"},
			{Name: "firstTypeArr", Origin: "optional", Note: "分项展示开关集合"},
			{Name: "creditRecordIdArr", Origin: "optional", Note: "具体记录展示开关集合"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
}

// legacyReadRecipes 是「已废弃但仍保留可取」的读配方。
//
// 维护者定案：「两个配方都存在就留着」。所以老接口不删，
// 但**必须标明为什么不该用**，否则留着就是留坑。
//
// 为什么独立成表：
//   - pageRecipes 是「1 dataType : 1 主配方」，一个 dataType 塞两条会静默覆盖；
//   - writeRecipes 被 TestWriteRecipes_ExactlyFourteenUniqueIDs 守着
//     「恰好 14 条写操作」，把读配方混进去会破坏那张表的语义。
//
// RecipeForID 会同时查 writeRecipes 与本表，所以这里的东西照样能通过
// GET /school/secondclass/recipe/:recipeId 取到。
var legacyReadRecipes = map[string]Recipe{
	"secondclass.act.getActivityByName": {
		ID: "secondclass.act.getActivityByName", Target: "secondclass",
		Method: "POST", Path: "/query/solrAct/v1.0.0/getActivityByName",
		ContentType: "form", Auth: clientAuth,
		Params: []RecipeParam{

			{Name: "title", Required: true, Origin: "client_local",
				Note: "【必填】活动名称关键字，空串会返回 code:11 参数错误"},
			{Name: "page", Origin: "optional", Note: "分页页码，从 1 开始"},
		},
		Fields: []RecipeField{}, Headers: deviceHeaders,
	},
}

// RecipeForID 按稳定配方 id 取配方（规格 §6.1 的独立端点用）。
//
// 查两张表：写类配方（writeRecipes）+ 已废弃的读配方（legacyReadRecipes）。
// 后者的存在意义是「老接口保留可取」——维护者定案两个都留着，
// 但读配方不能塞进 writeRecipes（那张表被测试守着「恰好 14 条写操作」）。
//
// 这是纯白名单查表：未知 id 返回 false，调用方据此回 400；绝不把用户输入的
// recipeId 拼进任何路径、键或出站 URL（后端零出站，规格 §3.3 / §6.8）。
//
// 与 RecipeFor 一样，返回前填好 URL。
func RecipeForID(recipeID string) (Recipe, bool) {
	r, ok := writeRecipes[recipeID]
	if !ok {
		r, ok = legacyReadRecipes[recipeID]
	}
	if !ok {
		return Recipe{}, false
	}
	r.URL = absoluteURL(r.Path)
	return r, true
}

// parseUpstreamCode 解析二课响应信封里的 code。
//
// 规格 §7.1 / §8.2：上游 code 类型不稳定——成功是字符串 "0"，未登录是数字 6，
// 还有 "2"/"104" 等字符串。必须按「字符串或数字」双类型处理，绝不假设单一类型。
// 本仓不为非零 code 定义错误码（那是客户端本地错误态，后端看不到），这里只做解析。
//
// 定位说明：这个函数是**契约口径的参考实现 + 回归夹具**，供纯函数单测锁定
// 「双类型」这条实测结论。它**不在**后端请求路径上——规格 §3.1 明确「本仓不复制
// 二课平台的响应壳，二课响应由客户端直接消费，后端完全不接触」，POST 回传体是
// {schemaVersion, payload}（payload 即实测的 content），不带上游 code/message。
// 故改为非导出（code-review NIT-2）：零生产调用者，导出只会误导成「后端会解析响应」。
//
// 返回 (code, true) 表示成功解析出整数 code；false 表示缺失/非数字/非法 JSON。
func parseUpstreamCode(raw []byte) (int, bool) {
	var env struct {
		Code json.RawMessage `json:"code"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Code) == 0 {
		return 0, false
	}

	code := bytes.TrimSpace(env.Code)
	if len(code) == 0 {
		return 0, false
	}
	if code[0] == '"' {
		var s string
		if err := json.Unmarshal(code, &s); err != nil {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	var n int
	if err := json.Unmarshal(code, &n); err != nil {
		return 0, false
	}
	return n, true
}

// RegisterRecipe 挂载写类配方下发端点。由 app 装配层在引擎就绪后调用；
// 全局签名+会话链已由引擎统一施加，本函数不注册任何豁免或 publicPath。
func RegisterRecipe(r gin.IRouter, svc *Service) {
	r.GET("/school/secondclass/recipe/:recipeId", recipeGetHandler(svc))
}

// recipeGetHandler 按稳定 id 下发一条写类配方。
//
// 纯静态数据：不依赖缓存层是否可用（未配 Redis 时仍可用，规格 §4.6 / §8.2），
// 也不做任何出站。下发本身记审计 secondclass.recipe_issue（规格 §6.11 / 决策 §四）。
func recipeGetHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {

		userID, ok := requireUserID(c)
		if !ok {
			return
		}

		recipeID := c.Param("recipeId")
		recipe, ok := RecipeForID(recipeID)
		if !ok {

			c.JSON(http.StatusBadRequest, errorResponse{
				Code:    "target_denied",
				Message: "不支持的配方 id",
			})
			return
		}

		out, injected := svc.InjectPUToken(c.Request.Context(), userID, recipe)

		result := "ok"
		if injected {
			result = "ok_with_token"
		}
		svc.audit(c.Request.Context(), userID, "secondclass.recipe_issue", result, recipeID)
		c.JSON(http.StatusOK, out)
	}
}
