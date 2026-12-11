package ngin

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"

	"os"
	"reflect"
	"runtime/debug"
	"strings"
	"time"

	mencache "github.com/niexqc/nlibs/ncache/mem_cache"
	rediscache "github.com/niexqc/nlibs/ncache/redis_cache"
	"github.com/niexqc/nlibs/nerror"
	"github.com/niexqc/nlibs/ntools"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/semaphore"
)

// GinLogger 接收gin框架默认的日志
//
// skipReqLogPaths 为需要跳过访问日志的路径，命中规则：
// ctx.Request.URL.Path 与给定值完全相等，或以其结尾(便于只写路由部分，
// 如 "/pub/UploadMeticData.do"，无需带服务名前缀)。命中后请求日志和响应摘要都不打印；
// 不传该参数时行为与旧版完全一致。
func LoggerHandlerFunc(showReqBody bool, skipReqLogPaths ...string) gin.HandlerFunc {
	slog.Debug("Add Middleware LoggerHandlerFunc")
	return func(ctx *gin.Context) {
		start := time.Now()
		skip := isSkipReqLogPath(ctx.Request.URL.Path, skipReqLogPaths)
		if !skip {
			nGinPrintReqLog(ctx, showReqBody)
		}
		ctx.Next()
		if skip {
			return
		}
		slog.Info(fmt.Sprintf("Resp:%s\t%v\t%dms", ctx.Request.RequestURI, ctx.Writer.Status(), time.Since(start).Milliseconds()))
	}
}

// isSkipReqLogPath 判断请求路径是否命中跳过请求日志的规则。
// skipPaths 为空时不跳过任何请求，与旧版行为一致。
func isSkipReqLogPath(reqPath string, skipPaths []string) bool {
	for _, skipPath := range skipPaths {
		if skipPath == "" {
			continue
		}
		if reqPath == skipPath || strings.HasSuffix(reqPath, skipPath) {
			return true
		}
	}
	return false
}

func nGinPrintReqLog(ctx *gin.Context, showReqBody bool) {
	headerVo := GetHeaderVoFromCtx(ctx)
	visitTar := headerVo.VisitTar
	rawQuery := ntools.If3(ctx.Request.URL.RawQuery == "", "Nil_NoRawQuery", ctx.Request.URL.RawQuery)
	reqMethod := ctx.Request.Method
	contentType := headerVo.ContentType
	visitSrc := ntools.If3(headerVo.VisitSrc == "", "No_VisitSrc", headerVo.VisitSrc)
	clientIp := ctx.ClientIP()

	agentStr := (&ntools.NString{S: ctx.Request.UserAgent()}).CutString(120)
	agentStr = ntools.If3(agentStr == "", "Nil_UnSetUserAgent", agentStr)

	logStr := fmt.Sprintf("Req:%s\t%s\t%s\t%s\t%s\t%s\t%s", visitTar, rawQuery, reqMethod, contentType, visitSrc, clientIp, agentStr)
	slog.Debug(logStr)
	// 打印原始请求参数
	if showReqBody {
		reqBodyStr := ""
		if strings.ContainsAny(contentType, "json") || strings.ContainsAny(contentType, "text") || strings.ContainsAny(contentType, "xml") {
			reqBodyStr = string(headerVo.ReqBody)
		} else {
			reqBodyStr = "Nil_ParseBody"
		}
		slog.Info(fmt.Sprintf("Url:%s ReqBody:%s", headerVo.VisitTar, reqBodyStr))
	}
}

// MaxConcurrentHandlerFunc 控制服务最大承载
func MaxConcurrentHandlerFunc(max int) gin.HandlerFunc {
	slog.Debug("Add Middleware MaxConcurrentHandlerFunc")
	sem := semaphore.NewWeighted(int64(max))
	return func(c *gin.Context) {
		// 尝试获取信号量,非阻塞模式，获取失败直接返回错误
		if !sem.TryAcquire(1) {
			c.AbortWithStatusJSON(429, gin.H{"error": "服务繁忙，请稍后重试"})
			return
		}
		defer sem.Release(1)
		//执行
		c.Next()
	}
}

// Recovery recover掉项目可能出现的错误
func RecoveryHandlerFunc() gin.HandlerFunc {
	slog.Debug("Add Middleware RecoveryHandlerFunc")
	return func(c *gin.Context) {
		defer recoveryErrorWork(c)
		c.Next()
	}
}

// 日志跟踪ID生成
func TraceIdGenHandlerFunc(traceIdPrefix string, redisService *rediscache.RedisService) gin.HandlerFunc {
	slog.Debug("Add Middleware TraceIdGenHandlerFunc")
	return func(c *gin.Context) {
		timeStr := time.Now().Format("20060102T150405")
		redisKeyStr := traceIdPrefix + timeStr
		keySeqNo, err := redisService.Int64Incr(redisKeyStr, 1200)
		if err != nil {
			slog.Error("无法生成日志跟踪编号", "err", err)
			panic(nerror.NewRunTimeErrorFmt("无法生成日志跟踪编号:%v", err.Error()))
		}
		traceId := fmt.Sprintf("%s%04d", redisKeyStr, keySeqNo)
		ntools.SlogSetTraceId(traceId)
		c.Next()
	}
}

// 日志跟踪ID生成 - MemCacheService
func TraceIdGenByMemCacheHandlerFunc(traceIdPrefix string, memCacheService *mencache.MemCacheService) gin.HandlerFunc {
	slog.Debug("Add Middleware TraceIdGenHandlerFunc")
	return func(c *gin.Context) {
		timeStr := time.Now().Format("20060102T150405")
		redisKeyStr := traceIdPrefix + timeStr
		keySeqNo, err := memCacheService.Int64Incr(redisKeyStr, 1200)
		if err != nil {
			slog.Error("无法生成日志跟踪编号", "err", err)
			panic(nerror.NewRunTimeErrorFmt("无法生成日志跟踪编号:%v", err.Error()))
		}
		traceId := fmt.Sprintf("%s%04d", redisKeyStr, keySeqNo)
		ntools.SlogSetTraceId(traceId)
		c.Next()
	}
}

// Header读取并设置
func HeaderSetHandlerFunc() gin.HandlerFunc {
	slog.Debug("Add Middleware HeaderSetHandlerFunc")

	readAndResetBody := func(c *gin.Context) []byte {
		// 1. 读取原始 Body 内容
		body, err := c.GetRawData()
		if err != nil {
			c.AbortWithError(http.StatusBadRequest, err)
			return body
		}
		// 2. 重写 GetBody 方法（关键！）
		c.Request.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewBuffer(body)), nil
		}
		// 3. 重置 Body 供后续使用
		c.Request.Body, _ = c.Request.GetBody()
		return body
	}

	return func(ctx *gin.Context) {
		ginHeaders := ctx.Request.Header
		heaerVo := NiexqGinHeaderVo{}
		heaerVo.UserAgent = ctx.Request.UserAgent()
		heaerVo.ContentType = ginHeaders.Get("Content-Type")
		heaerVo.ContentLength, _ = strconv.ParseInt(ginHeaders.Get("Content-Length"), 10, 64)

		if strings.Contains(heaerVo.ContentType, "application/json") {
			heaerVo.ReqBody = readAndResetBody(ctx)
		} else {
			heaerVo.ReqBody = []byte("在Header中赋值ReqBody只支持application/json的请求")
		}

		heaerVo.UserToken = ginHeaders.Get("User-Token")
		heaerVo.AppType = ginHeaders.Get("App-Type")
		heaerVo.AppVer = ginHeaders.Get("App-Ver")
		heaerVo.ClientTime = ginHeaders.Get("Client-Time")
		heaerVo.OneceStr = ginHeaders.Get("Onece-Str")
		heaerVo.VisitSrc = ginHeaders.Get("Visit-Src")
		heaerVo.VisitSign = ginHeaders.Get("Visit-Sign")
		heaerVo.UserIp = ctx.ClientIP()
		heaerVo.VisitTar = ctx.Request.RequestURI
		// slog.Debug("Headers:", "json", njson.Obj2StrWithPanicError(heaerVo))
		ctx.Set(reflect.TypeOf(heaerVo).Name(), &heaerVo)
		ctx.Next()
	}
}

func GetHeaderVoFromCtx(c *gin.Context) *NiexqGinHeaderVo {
	if v, exist := c.Get(reflect.TypeOf(NiexqGinHeaderVo{}).Name()); exist {
		if ne, ok := v.(*NiexqGinHeaderVo); ok {
			return ne
		}
	}
	return &NiexqGinHeaderVo{}
}

func recoveryErrorWork(c *gin.Context) {
	reqPath := c.Request.URL.Path
	if err := recover(); err != nil {
		//检查连接是否已断开
		var brokenPipe bool
		if ne, ok := err.(*net.OpError); ok {
			if se, ok := ne.Err.(*os.SyscallError); ok {
				if strings.Contains(strings.ToLower(se.Error()), "broken pipe") || strings.Contains(strings.ToLower(se.Error()), "connection reset by peer") {
					brokenPipe = true
				}
			}
		}
		httpRequest, _ := httputil.DumpRequest(c.Request, false)
		if brokenPipe {
			//发生了异常，但是连接已断开
			slog.Error(fmt.Sprintf("%s\t异常:%v\n%s\n%s", reqPath, err, string(httpRequest), "连接已断开"))
			c.Error(err.(error)) // nolint: errcheck
			c.Abort()
			return
		}
		//这里把错误输出出去
		if vze, ok := err.(*NiexqValidErr); ok {
			result := NewErrBaseResp(fmt.Sprintf("%v", vze.Error()))
			result.Code = RespCode_Valid_Err
			c.JSON(http.StatusOK, &result)
		} else if vze, ok := err.(*nerror.RunTimeErr); ok {
			if vze.SrcErr == nil {
				result := NewErrBaseResp(fmt.Sprintf("%v", vze.ErrDesc))
				result.Code = RespCode_RunTime_Err
				c.JSON(http.StatusOK, &result)
			} else {
				errStr := fmt.Sprintf("%v", vze.ErrDesc)
				if vze1, ok := vze.SrcErr.(*nerror.RunTimeErr); ok {
					errStr = fmt.Sprintf("1-%v,2-%v", errStr, vze1.Error())
				} else {
					slog.Error(fmt.Sprintf("%s\t异常:%v\n%s\n%s", reqPath, err, string(httpRequest), debug.Stack()))
				}
				result := NewErrBaseResp(errStr)
				result.Code = RespCode_RunTime_Err2
				c.JSON(http.StatusOK, &result)
			}
		} else {
			slog.Error(fmt.Sprintf("%s\t异常:%v\n%s\n%s", reqPath, err, string(httpRequest), debug.Stack()))
			result := NewErrBaseResp(fmt.Sprintf("%v", err))
			result.Code = RespCode_UnKnown_Err
			c.JSON(http.StatusOK, &result)
		}
		c.Abort()
	}
}
